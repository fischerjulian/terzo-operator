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
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	unitBindingDBName       = "trips"
	unitReaderBindingSecret = "app-reader-binding"
)

type fakeBindingVerifier struct {
	mu          sync.Mutex
	allowAccess map[string]string
	accessErr   error
	revokeErr   error
	accessCalls int
	revokeCalls int
}

func newFakeBindingVerifier() *fakeBindingVerifier {
	return &fakeBindingVerifier{allowAccess: map[string]string{}}
}

func (f *fakeBindingVerifier) VerifyAccess(_ context.Context, _ BindingProbeTarget, username, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accessCalls++
	if f.accessErr != nil {
		return f.accessErr
	}
	if want, ok := f.allowAccess[username]; ok && want != password {
		return fmt.Errorf("backend rejected password for %s", username)
	}
	return nil
}

func (f *fakeBindingVerifier) VerifyRevoked(_ context.Context, _ BindingProbeTarget, username, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokeCalls++
	if f.revokeErr != nil {
		return f.revokeErr
	}
	if want, ok := f.allowAccess[username]; ok && want == password {
		return fmt.Errorf("revoked binding principal %q is still accepted by Terzo backend", username)
	}
	return nil
}

func seedReadyBoundTerzo(t *testing.T, ctx context.Context, cl client.Client, name string) (*databasev1alpha1.Terzo, *corev1.Secret) {
	t.Helper()
	adminHash, err := hashArgon2idPHC("admin-secret")
	mustNoErr(t, err)
	baseUsers := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-users", Namespace: unitNamespace, UID: types.UID("uid-u-" + name)},
		Data:       map[string][]byte{usersSecretKey: []byte("alice:" + adminHash + ":all\n")},
	}
	tlsSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-tls", Namespace: unitNamespace, UID: types.UID("uid-t-" + name)},
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----\n"),
			corev1.TLSPrivateKeyKey: []byte("-----BEGIN PRIVATE KEY-----\nFAKE\n-----END PRIVATE KEY-----\n"),
		},
	}
	mustNoErr(t, cl.Create(ctx, baseUsers))
	mustNoErr(t, cl.Create(ctx, tlsSec))

	inst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: unitNamespace, UID: types.UID("uid-i-" + name), Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			UsersSecretName: baseUsers.Name,
			TLSSecretName:   tlsSec.Name,
			HighAvailability: &databasev1alpha1.TerzoHighAvailabilitySpec{
				Enabled:  true,
				Replicas: 3,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, inst))
	inst.Status.Phase = databasev1alpha1.TerzoPhaseReady
	mustNoErr(t, cl.Status().Update(ctx, inst))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name + "-0",
			Namespace: unitNamespace,
			Labels:    map[string]string{labelAppInstance: name, labelTerzoInstance: name},
		},
	}
	mustNoErr(t, cl.Create(ctx, pod))
	return inst, baseUsers
}

func testUnitTerzoServiceBindingLifecycle(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(64)
	verifier := newFakeBindingVerifier()
	terzoRec := &TerzoReconciler{Client: cl, Scheme: scheme, Recorder: recorder}
	bindRec := &TerzoBindingReconciler{Client: cl, Scheme: scheme, Recorder: recorder, Verifier: verifier}

	inst, baseUsers := seedReadyBoundTerzo(t, ctx, cl, "bind-db")

	// TerzoReconciler composes <instance>-managed-users and mounts it (never mutating base users Secret).
	mustReconcile(t, terzoRec, types.NamespacedName{Namespace: unitNamespace, Name: inst.Name}, requeueHAPollDelay)
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: inst.Name}, sts))
	foundManagedVol := false
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name == usersVolumeName && v.Secret != nil && v.Secret.SecretName == managedUsersSecretName(inst.Name) {
			foundManagedVol = true
		}
	}
	if !foundManagedVol {
		t.Fatalf("expected StatefulSet to mount %s, got %+v", managedUsersSecretName(inst.Name), sts.Spec.Template.Spec.Volumes)
	}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: inst.Name}, inst))
	inst.Status.Phase = databasev1alpha1.TerzoPhaseReady
	mustNoErr(t, cl.Status().Update(ctx, inst))

	b1, user1 := assertUnitCredentialBindingAndRotation(t, ctx, cl, bindRec, verifier, inst, baseUsers)
	assertUnitReferenceBindingAndRevocation(t, ctx, cl, scheme, terzoRec, bindRec, verifier, inst, b1, user1)
}

func assertUnitCredentialBindingAndRotation(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
	bindRec *TerzoBindingReconciler,
	verifier *fakeBindingVerifier,
	inst *databasev1alpha1.Terzo,
	baseUsers *corev1.Secret,
) (*databasev1alpha1.TerzoBinding, string) {
	t.Helper()
	// 1. Policy block (CSB-7): custom rights requesting `files` must fail before granting.
	badKey := types.NamespacedName{Namespace: unitNamespace, Name: "bad-policy"}
	badBinding := &databasev1alpha1.TerzoBinding{
		ObjectMeta: metav1.ObjectMeta{Name: badKey.Name, Namespace: badKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoBindingSpec{
			InstanceName: inst.Name,
			Role:         databasev1alpha1.TerzoBindingRoleCustom,
			CustomRights: "read=* files",
		},
	}
	mustNoErr(t, cl.Create(ctx, badBinding))
	mustReconcile(t, bindRec, badKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, badKey, badBinding))
	deg := apimeta.FindStatusCondition(badBinding.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if badBinding.Status.Phase != databasev1alpha1.TerzoBindingPhaseFailed || deg == nil || deg.Reason != reasonPolicyRejected {
		t.Fatalf("expected Failed/PolicyRejected for files grant, got phase=%s deg=%+v", badBinding.Status.Phase, deg)
	}

	// 2. Credential binding with initial backend sync delay (CSB-5 + CSB-9): no premature Secret published!
	b1Key := types.NamespacedName{Namespace: unitNamespace, Name: "app-reader"}
	b1 := &databasev1alpha1.TerzoBinding{
		ObjectMeta: metav1.ObjectMeta{Name: b1Key.Name, Namespace: b1Key.Namespace, UID: "uid-b1", Generation: 1},
		Spec: databasev1alpha1.TerzoBindingSpec{
			InstanceName: inst.Name,
			Role:         databasev1alpha1.TerzoBindingRoleReadOnly,
			Database:     unitBindingDBName,
			EndpointMode: databasev1alpha1.TerzoBindingEndpointReadOnly,
		},
	}
	mustNoErr(t, cl.Create(ctx, b1))

	verifier.accessErr = fmt.Errorf("kubelet secret not synced yet")
	mustReconcile(t, bindRec, b1Key, requeueBindingVerifyDelay)
	mustNoErr(t, cl.Get(ctx, b1Key, b1))
	if b1.Status.Phase != databasev1alpha1.TerzoBindingPhasePending || b1.Status.BackendGranted || b1.Status.Published {
		t.Fatalf("expected Pending before verify, got %+v", b1.Status)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: unitReaderBindingSecret}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("CSB-9 violation: consumer Secret published before verification, err=%v", err)
	}

	// Backend accepts -> publishes servicebinding.io Secret & sets Ready=True.
	verifier.accessErr = nil
	mustReconcile(t, bindRec, b1Key, 0)
	mustNoErr(t, cl.Get(ctx, b1Key, b1))
	if b1.Status.Phase != databasev1alpha1.TerzoBindingPhaseReady || !b1.Status.BackendGranted || !b1.Status.Published ||
		b1.Status.Binding == nil || b1.Status.Binding.Name != unitReaderBindingSecret ||
		b1.Status.EffectiveRights != "read=TRIPS" || !strings.Contains(b1.Status.Endpoint, "bind-db-ro.default.svc:50051") {
		t.Fatalf("unexpected Ready binding status: %+v", b1.Status)
	}

	sec1 := &corev1.Secret{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: unitReaderBindingSecret}, sec1))
	pw1 := string(sec1.Data[bindingSecretPasswordKey])
	user1 := string(sec1.Data[bindingSecretUsernameKey])
	if string(sec1.Data[bindingSecretTypeKey]) != serviceBindingTypeValue || pw1 == "" || len(sec1.Data[bindingSecretCACertKey]) == 0 {
		t.Fatalf("incomplete consumer Secret payload: keys=%v", sec1.Data)
	}

	// Live Pod annotation bumped; base users Secret untouched.
	pod := &corev1.Pod{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: inst.Name + "-0"}, pod))
	if pod.Annotations[usersSyncHashAnnotation] == "" {
		t.Fatalf("expected live pod users-sync annotation to be populated")
	}
	baseAfter := &corev1.Secret{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: baseUsers.Name}, baseAfter))
	if strings.Contains(string(baseAfter.Data[usersSecretKey]), user1) {
		t.Fatalf("operator must NEVER mutate user-owned spec.usersSecretName")
	}

	// 3. In-place password rotation (Layer 2: spec.rotationGeneration 0 -> 1).
	b1.Spec.RotationGeneration = 1
	b1.Generation = 2
	mustNoErr(t, cl.Update(ctx, b1))
	mustReconcile(t, bindRec, b1Key, 0)
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: unitReaderBindingSecret}, sec1))
	if pwRot := string(sec1.Data[bindingSecretPasswordKey]); pwRot == pw1 || pwRot == "" {
		t.Fatalf("expected rotated password to differ from initial password")
	}
	mustNoErr(t, cl.Get(ctx, b1Key, b1))
	if b1.Status.ObservedRotationGeneration != 1 || b1.Status.RotatedAt == nil {
		t.Fatalf("expected ObservedRotationGeneration=1 and RotatedAt set, got %+v", b1.Status)
	}
	return b1, user1
}

func assertUnitReferenceBindingAndRevocation(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
	scheme *runtime.Scheme,
	terzoRec *TerzoReconciler,
	bindRec *TerzoBindingReconciler,
	verifier *fakeBindingVerifier,
	inst *databasev1alpha1.Terzo,
	b1 *databasev1alpha1.TerzoBinding,
	user1 string,
) {
	t.Helper()
	// 4. Second binding using `type: credential-reference` (CSB-2: no raw password duplication).
	refSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ext-app-creds", Namespace: unitNamespace},
		Data: map[string][]byte{
			bindingSecretUsernameKey: []byte("ext_writer"),
			bindingSecretPasswordKey: []byte("ext-pw-1"),
		},
	}
	mustNoErr(t, cl.Create(ctx, refSec))
	b2Key := types.NamespacedName{Namespace: unitNamespace, Name: "app-writer-ref"}
	b2 := &databasev1alpha1.TerzoBinding{
		ObjectMeta: metav1.ObjectMeta{Name: b2Key.Name, Namespace: b2Key.Namespace, UID: "uid-b2", Generation: 1},
		Spec: databasev1alpha1.TerzoBindingSpec{
			InstanceName:         inst.Name,
			Type:                 databasev1alpha1.TerzoBindingTypeCredentialReference,
			Role:                 databasev1alpha1.TerzoBindingRoleReadWrite,
			Database:             unitBindingDBName,
			CredentialsSecretRef: &databasev1alpha1.TerzoBindingCredentialsRef{Name: refSec.Name},
		},
	}
	mustNoErr(t, cl.Create(ctx, b2))
	mustReconcile(t, bindRec, b2Key, 0)
	sec2 := &corev1.Secret{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: "app-writer-ref-binding"}, sec2))
	if _, duplicated := sec2.Data[bindingSecretPasswordKey]; duplicated {
		t.Fatalf("credential-reference binding must NOT duplicate raw password into published Secret")
	}
	if string(sec2.Data[bindingSecretCredRefKey]) != refSec.Name || string(sec2.Data[bindingSecretUsernameKey]) != "ext_writer" {
		t.Fatalf("unexpected credential-reference published Secret: %v", sec2.Data)
	}

	if reqs := terzoRec.requestsForBinding(ctx, b1); len(reqs) != 1 || reqs[0].Name != inst.Name {
		t.Fatalf("requestsForBinding unexpected: %v", reqs)
	}
	if reqs := bindRec.requestsForTerzo(ctx, inst); len(reqs) != 3 {
		t.Fatalf("requestsForTerzo expected 3 bindings, got %v", reqs)
	}
	if reqs := bindRec.requestsForCredentialsSecret(ctx, refSec); len(reqs) != 1 || reqs[0].Name != b2.Name {
		t.Fatalf("requestsForCredentialsSecret unexpected: %v", reqs)
	}

	// 5. Delete binding 1 with DSB-6 residual-access retry: keeps Secret & finalizer while backend still accepts!
	b1Key := types.NamespacedName{Namespace: unitNamespace, Name: b1.Name}
	mustNoErr(t, cl.Delete(ctx, b1))
	verifier.revokeErr = fmt.Errorf("still accepted on backend")
	mustReconcile(t, bindRec, b1Key, requeueBindingVerifyDelay)
	mustNoErr(t, cl.Get(ctx, b1Key, b1))
	if b1.Status.Phase != databasev1alpha1.TerzoBindingPhaseRevoking || b1.Status.Revoked {
		t.Fatalf("expected Revoking with Revoked=false while residual access persists, got %+v", b1.Status)
	}
	managed := &corev1.Secret{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: managedUsersSecretName(inst.Name)}, managed))
	if strings.Contains(string(managed.Data[usersSecretKey]), user1) || !strings.Contains(string(managed.Data[usersSecretKey]), "ext_writer:") {
		t.Fatalf("unexpected managed users.txt after partial unbind: %s", string(managed.Data[usersSecretKey]))
	}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: unitReaderBindingSecret}, &corev1.Secret{}))

	// Backend rejects revoked credentials -> consumer Secret deleted & finalizer removed!
	verifier.revokeErr = nil
	mustReconcile(t, bindRec, b1Key, 0)
	if err := cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: unitReaderBindingSecret}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected consumer Secret to be deleted after revocation, got %v", err)
	}
	if err := cl.Get(ctx, b1Key, &databasev1alpha1.TerzoBinding{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected TerzoBinding deleted after finalizer removal, got %v", err)
	}

	// 6. Deleting last binding on an instance with NO base users emits locked sentinel so Terzo reloads.
	bareInst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: "bare-inst", Namespace: unitNamespace, UID: "uid-bare"},
		Spec:       databasev1alpha1.TerzoSpec{Image: unitTerzoImage},
	}
	mustNoErr(t, cl.Create(ctx, bareInst))
	mustNoErr(t, syncManagedUsersSecret(ctx, cl, scheme, bareInst, &managedUsersMutation{bindingName: "last", deleteEntry: true}))
	bareManaged := &corev1.Secret{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: managedUsersSecretName(bareInst.Name)}, bareManaged))
	if !strings.Contains(string(bareManaged.Data[usersSecretKey]), lockedSentinelUsername+":") {
		t.Fatalf("expected locked sentinel line when managed users.txt has 0 users, got: %s", string(bareManaged.Data[usersSecretKey]))
	}
}

func testUnitTerzoBindingVerifierAndRights(t *testing.T) {
	validCases := []struct {
		spec databasev1alpha1.TerzoBindingSpec
		want string
	}{
		{databasev1alpha1.TerzoBindingSpec{}, "read=*"},
		{databasev1alpha1.TerzoBindingSpec{Role: databasev1alpha1.TerzoBindingRoleReadOnly, Database: unitBindingDBName}, "read=TRIPS"},
		{databasev1alpha1.TerzoBindingSpec{Role: databasev1alpha1.TerzoBindingRoleReadWrite, Database: unitBindingDBName}, "write=TRIPS"},
		{databasev1alpha1.TerzoBindingSpec{Role: databasev1alpha1.TerzoBindingRoleDatabaseAdmin, Database: unitBindingDBName}, "create=TRIPS"},
		{databasev1alpha1.TerzoBindingSpec{Role: databasev1alpha1.TerzoBindingRoleCustom, CustomRights: "read=shared write=trips:car_*"}, "read=SHARED write=TRIPS:CAR_*"},
	}
	for _, tc := range validCases {
		got, err := resolveBindingRights(&tc.spec)
		if err != nil || got != tc.want {
			t.Fatalf("resolveBindingRights(%+v) = (%q, %v), want (%q, nil)", tc.spec, got, err, tc.want)
		}
	}
	invalidSpecs := []databasev1alpha1.TerzoBindingSpec{
		{Role: databasev1alpha1.TerzoBindingRoleDatabaseAdmin},
		{Role: databasev1alpha1.TerzoBindingRoleDatabaseAdmin, Database: "*"},
		{Role: databasev1alpha1.TerzoBindingRoleCustom, CustomRights: "all"},
		{Role: databasev1alpha1.TerzoBindingRoleCustom, CustomRights: "read=* files"},
		{Role: databasev1alpha1.TerzoBindingRoleCustom, CustomRights: "create=db:obj"},
		{Role: databasev1alpha1.TerzoBindingRoleCustom, CustomRights: "none"},
		{Role: databasev1alpha1.TerzoBindingRoleCustom, CustomRights: "bogus=db"},
	}
	for _, sp := range invalidSpecs {
		if got, err := resolveBindingRights(&sp); err == nil {
			t.Fatalf("expected resolveBindingRights(%+v) to fail, got %q", sp, got)
		}
	}

	hash, err := hashArgon2idPHC("s3cret-pw")
	mustNoErr(t, err)
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected Argon2id PHC prefix: %s", hash)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	mustNoErr(t, err)
	defer func() { _ = ln.Close() }()

	allowedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("tb_good:pw_good"))
	srv := grpc.NewServer(grpc.ForceServerCodec(flightRawCodec{}))
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "arrow.flight.protocol.FlightService",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Handshake",
			ServerStreams: true,
			ClientStreams: true,
			Handler: func(_ any, stream grpc.ServerStream) error {
				md, _ := metadata.FromIncomingContext(stream.Context())
				auth := md.Get("authorization")
				if len(auth) == 0 || auth[0] != allowedAuth {
					return status.Error(codes.Unauthenticated, "wrong user name or password")
				}
				_ = stream.SetHeader(metadata.Pairs("authorization", "Bearer tzt1.ok"))
				var req flightRawBytes
				_ = stream.RecvMsg(&req)
				resp := flightRawBytes{}
				return stream.SendMsg(&resp)
			},
		}},
	}, struct{}{})
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()

	v := &FlightBindingVerifier{Timeout: 3 * time.Second}
	target := BindingProbeTarget{Address: ln.Addr().String(), UseTLS: false}
	mustNoErr(t, v.VerifyAccess(context.Background(), target, "tb_good", "pw_good"))
	if err := v.VerifyAccess(context.Background(), target, "tb_good", "wrong"); err == nil {
		t.Fatalf("expected VerifyAccess to fail for wrong password")
	}
	mustNoErr(t, v.VerifyRevoked(context.Background(), target, "tb_revoked", "pw_old"))
	if err := v.VerifyRevoked(context.Background(), target, "tb_good", "pw_good"); err == nil {
		t.Fatalf("expected VerifyRevoked to fail when credentials are still accepted")
	}
}
