/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	managedUsersSecretSuffix  = "-managed-users"
	bindingEntryKeyPrefix     = "binding."
	usersSyncHashAnnotation   = "database.terzo.io/users-sync-hash"
	lockedSentinelUsername    = "__terzo_locked__"
	managedUsersHeaderComment = "# managed by terzo-operator; do not edit manually"

	// Argon2id parameters matching Rust `argon2::Argon2::default()` used by terzo-query::users.
	argon2Time    uint32 = 2
	argon2Memory  uint32 = 19456
	argon2Threads uint8  = 1
	argon2KeyLen  uint32 = 32
	argon2SaltLen        = 16
)

var (
	terzoIdentPattern  = regexp.MustCompile(`^[A-Za-z0-9_*]+$`)
	terzoUserSanitizer = regexp.MustCompile(`[^a-z0-9_]+`)
)

// BindingProbeTarget describes the live Arrow Flight SQL endpoint used to prove
// backend credential grant (CSB-5) and revocation (DSB-6).
type BindingProbeTarget struct {
	Address    string
	ServerName string
	TLSCA      []byte
	UseTLS     bool
}

// BindingVerifier proves against the live Terzo backend that a binding principal
// is accepted on grant/rotation (CSB-5) and rejected on revocation (DSB-6).
type BindingVerifier interface {
	VerifyAccess(ctx context.Context, target BindingProbeTarget, username, password string) error
	VerifyRevoked(ctx context.Context, target BindingProbeTarget, username, password string) error
}

// managedUsersMutation represents an atomic binding add/update or removal inside
// `<instance>-managed-users`.
type managedUsersMutation struct {
	bindingName string
	deleteEntry bool
	username    string
	hash        string
	rights      string
}

func managedUsersSecretName(instanceName string) string {
	return instanceName + managedUsersSecretSuffix
}

func bindingSecretEntryKey(bindingName string) string {
	return bindingEntryKeyPrefix + bindingName
}

// hashArgon2idPHC produces a standard PHC Argon2id string compatible with Rust `argon2::PasswordHash`.
func hashArgon2idPHC(password string) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", fmt.Errorf("generate argon2id salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	saltB64 := base64.RawStdEncoding.EncodeToString(salt)
	keyB64 := base64.RawStdEncoding.EncodeToString(key)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argon2Memory, argon2Time, argon2Threads, saltB64, keyB64), nil
}

// generateRandomPassword returns a 32-byte cryptographically random base64url password.
func generateRandomPassword() (string, error) {
	raw := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", fmt.Errorf("generate binding password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// generateBindingUsername returns a distinct, collision-resistant Terzo username per binding.
func generateBindingUsername(binding *databasev1alpha1.TerzoBinding) string {
	clean := strings.Trim(terzoUserSanitizer.ReplaceAllString(strings.ToLower(binding.Name), "_"), "_")
	if clean == "" {
		clean = "binding"
	}
	if len(clean) > 28 {
		clean = clean[:28]
	}
	suffixSource := string(binding.UID)
	if suffixSource == "" {
		suffixSource = binding.Namespace + "/" + binding.Name
	}
	sum := sha256.Sum256([]byte(suffixSource))
	return fmt.Sprintf("tb_%s_%s", clean, hex.EncodeToString(sum[:4]))
}

// validateTerzoUsername enforces Terzo's `users.rs` username syntax (`check_name`).
func validateTerzoUsername(name string) error {
	if name == "" || strings.TrimSpace(name) != name || strings.HasPrefix(name, "#") ||
		strings.ContainsAny(name, ":\n\r\t ") {
		return fmt.Errorf("username %q must be non-empty without ':', whitespace, or leading '#'", name)
	}
	if name == lockedSentinelUsername {
		return fmt.Errorf("username %q is reserved", name)
	}
	return nil
}

// resolveBindingRights compiles least-privilege Terzo rights for a TerzoBindingSpec (CSB-7).
// Host-filesystem `files` and wildcard `all` rights are unconditionally refused.
func resolveBindingRights(spec *databasev1alpha1.TerzoBindingSpec) (string, error) {
	role := spec.Role
	if role == "" {
		role = databasev1alpha1.TerzoBindingRoleReadOnly
	}
	db := strings.ToUpper(strings.TrimSpace(spec.Database))

	switch role {
	case databasev1alpha1.TerzoBindingRoleReadOnly:
		if db == "" {
			db = "*"
		}
		return "read=" + db, nil
	case databasev1alpha1.TerzoBindingRoleReadWrite:
		if db == "" {
			db = "*"
		}
		return "write=" + db, nil
	case databasev1alpha1.TerzoBindingRoleDatabaseAdmin:
		if db == "" || db == "*" {
			return "", fmt.Errorf("role %q requires an explicit spec.database name (wildcard '*' is refused by least-privilege policy)", role)
		}
		return "create=" + db, nil
	case databasev1alpha1.TerzoBindingRoleCustom:
		return validateCustomRights(spec.CustomRights)
	default:
		return "", fmt.Errorf("unsupported binding role %q", role)
	}
}

func validateCustomRights(raw string) (string, error) {
	words := strings.Fields(raw)
	if len(words) == 0 {
		return "", fmt.Errorf("spec.customRights must not be empty when role is custom")
	}
	normalized := make([]string, 0, len(words))
	for _, word := range words {
		lower := strings.ToLower(word)
		if lower == "all" || lower == "files" {
			return "", fmt.Errorf("right %q is forbidden on service bindings (least-privilege policy forbids host 'files' and 'all')", word)
		}
		if lower == "none" {
			return "", fmt.Errorf("right %q grants no access; specify explicit read=/write=/create= scopes", word)
		}
		level, names, ok := strings.Cut(word, "=")
		if !ok || names == "" {
			return "", fmt.Errorf("invalid custom right %q: expected read=NAMES, write=NAMES, or create=NAMES", word)
		}
		lvlLower := strings.ToLower(level)
		if lvlLower != "read" && lvlLower != "write" && lvlLower != "create" {
			return "", fmt.Errorf("invalid custom right level %q in %q (allowed: read, write, create)", level, word)
		}
		parts := strings.Split(names, ",")
		normParts := make([]string, 0, len(parts))
		for _, part := range parts {
			if dbObj, obj, hasObj := strings.Cut(part, ":"); hasObj {
				if lvlLower == "create" {
					return "", fmt.Errorf("create right %q applies to whole databases, not object %q", word, part)
				}
				if !terzoIdentPattern.MatchString(dbObj) || !terzoIdentPattern.MatchString(obj) {
					return "", fmt.Errorf("invalid database:object pattern %q in %q", part, word)
				}
				normParts = append(normParts, strings.ToUpper(dbObj)+":"+strings.ToUpper(obj))
			} else {
				if !terzoIdentPattern.MatchString(part) {
					return "", fmt.Errorf("invalid database pattern %q in %q", part, word)
				}
				normParts = append(normParts, strings.ToUpper(part))
			}
		}
		normalized = append(normalized, lvlLower+"="+strings.Join(normParts, ","))
	}
	return strings.Join(normalized, " "), nil
}

func parseUsersFileEntries(raw string) ([]string, map[string]bool) {
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	users := make(map[string]bool)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		name, _, ok := strings.Cut(trimmed, ":")
		if ok && name != "" {
			users[name] = true
		}
		out = append(out, trimmed)
	}
	return out, users
}

// syncManagedUsersSecret atomically merges base `spec.usersSecretName` (never mutated)
// with all active `TerzoBinding` Argon2id entries into `<instance>-managed-users` and
// bumps a live Pod annotation so kubelet refreshes `/etc/terzo/users/users.txt` without restart.
func syncManagedUsersSecret(
	ctx context.Context,
	cl client.Client,
	scheme *runtime.Scheme,
	instance *databasev1alpha1.Terzo,
	mut *managedUsersMutation,
) error {
	var baseLines []string
	baseUsers := map[string]bool{}
	if instance.Spec.UsersSecretName != "" {
		baseSecret := &corev1.Secret{}
		baseKey := types.NamespacedName{Namespace: instance.Namespace, Name: instance.Spec.UsersSecretName}
		if err := cl.Get(ctx, baseKey, baseSecret); err != nil {
			return fmt.Errorf("read base users secret %s: %w", instance.Spec.UsersSecretName, err)
		}
		baseLines, baseUsers = parseUsersFileEntries(string(baseSecret.Data[usersSecretKey]))
	}

	if mut != nil && !mut.deleteEntry && baseUsers[mut.username] {
		return fmt.Errorf("binding username %q collides with an existing user in spec.usersSecretName %q",
			mut.username, instance.Spec.UsersSecretName)
	}

	secretKey := types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      managedUsersSecretName(instance.Name),
	}

	var syncHash string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		managed := &corev1.Secret{}
		createNew := false
		if err := cl.Get(ctx, secretKey, managed); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			createNew = true
			managed = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretKey.Name,
					Namespace: secretKey.Namespace,
					Labels: map[string]string{
						labelAppName:       serviceBindingTypeValue,
						labelAppInstance:   instance.Name,
						labelAppManagedBy:  fieldOwner,
						labelTerzoInstance: instance.Name,
					},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{},
			}
		}
		if managed.Data == nil {
			managed.Data = map[string][]byte{}
		}

		// Preserve all existing binding.* entries and apply optional mutation.
		if mut != nil {
			entryKey := bindingSecretEntryKey(mut.bindingName)
			if mut.deleteEntry {
				delete(managed.Data, entryKey)
			} else {
				// Prevent collision with another active binding's username (CSB-4).
				for k, v := range managed.Data {
					if !strings.HasPrefix(k, bindingEntryKeyPrefix) || k == entryKey {
						continue
					}
					existingUser, _, _ := strings.Cut(strings.TrimSpace(string(v)), ":")
					if existingUser == mut.username {
						return fmt.Errorf("binding username %q collides with binding %q",
							mut.username, strings.TrimPrefix(k, bindingEntryKeyPrefix))
					}
				}
				managed.Data[entryKey] = []byte(fmt.Sprintf("%s:%s:%s", mut.username, mut.hash, mut.rights))
			}
		}

		// Reassemble deterministic users.txt: base entries + sorted binding entries.
		bindingKeys := make([]string, 0, len(managed.Data))
		for k := range managed.Data {
			if strings.HasPrefix(k, bindingEntryKeyPrefix) {
				bindingKeys = append(bindingKeys, k)
			}
		}
		sort.Strings(bindingKeys)

		mergedLines := make([]string, 0, 2+len(baseLines)+len(bindingKeys))
		mergedLines = append(mergedLines, managedUsersHeaderComment)
		mergedLines = append(mergedLines, baseLines...)
		for _, k := range bindingKeys {
			if line := strings.TrimSpace(string(managed.Data[k])); line != "" {
				mergedLines = append(mergedLines, line)
			}
		}
		if len(mergedLines) == 1 {
			// Terzo's UsersFile::current() retains previous users if users.txt becomes empty.
			// Emit a locked unloginable placeholder so revoking the last binding always reloads.
			randPw, err := generateRandomPassword()
			if err != nil {
				return err
			}
			lockedHash, err := hashArgon2idPHC(randPw)
			if err != nil {
				return err
			}
			mergedLines = append(mergedLines, fmt.Sprintf("%s:%s:none", lockedSentinelUsername, lockedHash))
		}
		usersContent := []byte(strings.Join(mergedLines, "\n") + "\n")
		sum := sha256.Sum256(usersContent)
		syncHash = hex.EncodeToString(sum[:8])
		managed.Data[usersSecretKey] = usersContent

		if err := controllerutil.SetControllerReference(instance, managed, scheme); err != nil {
			return fmt.Errorf("set owner reference on managed users Secret: %w", err)
		}
		if createNew {
			return cl.Create(ctx, managed)
		}
		return cl.Update(ctx, managed)
	})
	if err != nil {
		return err
	}

	// Best-effort bump of a live Pod annotation (never PodTemplateSpec) to trigger
	// fast kubelet Secret volume refresh without restarting running Terzo Pods.
	return bumpPodsUsersSyncAnnotation(ctx, cl, instance, syncHash)
}

func bumpPodsUsersSyncAnnotation(
	ctx context.Context,
	cl client.Client,
	instance *databasev1alpha1.Terzo,
	syncHash string,
) error {
	podList := &corev1.PodList{}
	if err := cl.List(ctx, podList,
		client.InNamespace(instance.Namespace),
		client.MatchingLabels{labelAppInstance: instance.Name},
	); err != nil {
		return fmt.Errorf("list pods for managed-users sync: %w", err)
	}
	for i := range podList.Items {
		pod := &podList.Items[i]
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if pod.Annotations != nil && pod.Annotations[usersSyncHashAnnotation] == syncHash {
			continue
		}
		base := pod.DeepCopy()
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[usersSyncHashAnnotation] = syncHash
		if err := cl.Patch(ctx, pod, client.MergeFrom(base)); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("patch users-sync annotation on pod %s: %w", pod.Name, err)
		}
	}
	return nil
}

// ---- Live Arrow Flight SQL DoHandshake Binding Verifier (CSB-5 / DSB-6) ----

type flightRawBytes []byte

type flightRawCodec struct{}

func (flightRawCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.(*flightRawBytes)
	if !ok {
		return nil, fmt.Errorf("flightRawCodec: unexpected marshal type %T", v)
	}
	return []byte(*b), nil
}

func (flightRawCodec) Unmarshal(data []byte, v any) error {
	b, ok := v.(*flightRawBytes)
	if !ok {
		return fmt.Errorf("flightRawCodec: unexpected unmarshal type %T", v)
	}
	*b = append((*b)[:0], data...)
	return nil
}

func (flightRawCodec) Name() string { return "proto" }

var _ encoding.Codec = flightRawCodec{}

// FlightBindingVerifier dials the live Terzo Arrow Flight SQL endpoint over gRPC
// (with TLS when configured) and performs a real DoHandshake authentication check.
type FlightBindingVerifier struct {
	Timeout time.Duration
}

func (v *FlightBindingVerifier) timeout() time.Duration {
	if v != nil && v.Timeout > 0 {
		return v.Timeout
	}
	return 5 * time.Second
}

func (v *FlightBindingVerifier) handshake(
	ctx context.Context,
	target BindingProbeTarget,
	username, password string,
) error {
	callCtx, cancel := context.WithTimeout(ctx, v.timeout())
	defer cancel()

	var transportOpt grpc.DialOption
	if target.UseTLS {
		pool := x509.NewCertPool()
		if len(target.TLSCA) > 0 {
			pool.AppendCertsFromPEM(target.TLSCA)
		}
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
			ServerName: target.ServerName,
		}
		transportOpt = grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg))
	} else {
		transportOpt = grpc.WithTransportCredentials(insecure.NewCredentials())
	}

	conn, err := grpc.NewClient(target.Address, transportOpt, grpc.WithDefaultCallOptions(grpc.ForceCodec(flightRawCodec{})))
	if err != nil {
		return fmt.Errorf("dial flight endpoint %s: %w", target.Address, err)
	}
	defer func() { _ = conn.Close() }()

	basic := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	mdCtx := metadata.AppendToOutgoingContext(callCtx, "authorization", "Basic "+basic)
	desc := &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}
	stream, err := conn.NewStream(mdCtx, desc, "/arrow.flight.protocol.FlightService/Handshake")
	if err != nil {
		return err
	}
	req := flightRawBytes{}
	if err := stream.SendMsg(&req); err != nil {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	hdrs, err := stream.Header()
	if err != nil {
		return err
	}
	var resp flightRawBytes
	for {
		if err := stream.RecvMsg(&resp); err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
	}
	authVals := hdrs.Get("authorization")
	if len(authVals) == 0 {
		return fmt.Errorf("flight handshake returned no authorization bearer header")
	}
	tok := strings.TrimPrefix(authVals[0], "Bearer ")
	tok = strings.TrimPrefix(tok, "bearer ")
	if tok == "" {
		return fmt.Errorf("flight handshake returned empty bearer token")
	}
	return nil
}

// VerifyAccess proves that Terzo accepts (username, password) over live Flight SQL DoHandshake (CSB-5).
func (v *FlightBindingVerifier) VerifyAccess(
	ctx context.Context,
	target BindingProbeTarget,
	username, password string,
) error {
	return v.handshake(ctx, target, username, password)
}

// VerifyRevoked proves that Terzo rejects (username, password) with Unauthenticated (DSB-6).
func (v *FlightBindingVerifier) VerifyRevoked(
	ctx context.Context,
	target BindingProbeTarget,
	username, password string,
) error {
	err := v.handshake(ctx, target, username, password)
	if err == nil {
		return fmt.Errorf("revoked binding principal %q is still accepted by Terzo backend", username)
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.Unauthenticated {
		return nil
	}
	return fmt.Errorf("expected Unauthenticated for revoked principal %q, got: %w", username, err)
}
