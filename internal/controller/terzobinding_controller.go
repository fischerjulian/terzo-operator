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
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	bindingCleanupFinalizer    = "database.terzo.io/binding-cleanup"
	bindingSecretTypeKey       = "type"
	bindingSecretProviderKey   = "provider"
	bindingSecretHostKey       = "host"
	bindingSecretPortKey       = "port"
	bindingSecretSchemeKey     = "scheme"
	bindingSecretURIKey        = "uri"
	bindingSecretUsernameKey   = "username"
	bindingSecretPasswordKey   = "password"
	bindingSecretDatabaseKey   = "database"
	bindingSecretRightsKey     = "rights"
	bindingSecretCredRefKey    = "credentialsSecretRef"
	bindingSecretCACertKey     = "ca.crt"
	bindingSourceRVAnnotation  = "database.terzo.io/credentials-source-rv"
	reasonPolicyRejected       = "PolicyRejected"
	reasonBackendSyncPending   = "BackendSyncPending"
	reasonRevocationPending    = "RevocationPending"
	reasonBindingReady         = "BindingReady"
	requeueBindingVerifyDelay  = 2 * time.Second
	serviceBindingTypeValue    = "terzo"
	serviceBindingProviderName = "terzo-operator"
)

type pendingBindingCredential struct {
	username           string
	password           string
	hash               string
	rights             string
	rotationGeneration int64
	sourceRV           string
}

type resolvedBindingTarget struct {
	instance       *databasev1alpha1.Terzo
	bindingType    databasev1alpha1.TerzoBindingType
	effectiveRight string
	secretName     string
	svcHost        string
	flightPort     int32
	scheme         string
	endpoint       string
	tlsCA          []byte
	probeTarget    BindingProbeTarget
}

// TerzoBindingReconciler reconciles TerzoBinding objects (UC-CSB / UC-DSB).
type TerzoBindingReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Verifier BindingVerifier

	pendingMu    sync.Mutex
	pendingCreds map[types.NamespacedName]pendingBindingCredential
}

// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobindings/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete

// Reconcile drives a TerzoBinding through precondition validation (CSB-1..3),
// least-privilege rights enforcement (CSB-7), credential grant & zero-restart
// managed-users synchronization (CSB-4..5), live Arrow Flight SQL verification
// before consumer Secret publication (CSB-6 / CSB-9), in-place rotation, and
// finalizer-guarded revocation with residual-access proof on deletion (DSB-1..8).
func (r *TerzoBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("terzobinding", req.NamespacedName)
	binding := &databasev1alpha1.TerzoBinding{}
	if err := r.Get(ctx, req.NamespacedName, binding); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !binding.DeletionTimestamp.IsZero() {
		return r.reconcileBindingDeletion(ctx, req.NamespacedName, binding)
	}

	if err := r.ensureBindingFinalizer(ctx, binding); err != nil {
		return ctrl.Result{}, err
	}

	target, failReason, err := r.validateBindingPrerequisites(ctx, binding)
	if err != nil {
		log.Info("binding blocked by precondition or policy", "reason", failReason, "detail", err.Error())
		if !hasDegradedReasonAndMessage(binding.Status.Conditions, failReason, err.Error()) {
			r.event(binding, corev1.EventTypeWarning, failReason, err.Error())
		}
		if statusErr := r.setBindingFailedStatus(ctx, req.NamespacedName, binding, failReason, err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
	}

	cred, needsSync, isRotation, err := r.prepareBindingCredentials(ctx, req.NamespacedName, binding, target)
	if err != nil {
		log.Info("binding credential preparation failed", "detail", err.Error())
		if !hasDegradedReasonAndMessage(binding.Status.Conditions, reasonPrerequisiteMissing, err.Error()) {
			r.event(binding, corev1.EventTypeWarning, reasonPrerequisiteMissing, err.Error())
		}
		if statusErr := r.setBindingFailedStatus(ctx, req.NamespacedName, binding, reasonPrerequisiteMissing, err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
	}

	if needsSync {
		mut := &managedUsersMutation{
			bindingName: binding.Name,
			username:    cred.username,
			hash:        cred.hash,
			rights:      cred.rights,
		}
		if err := syncManagedUsersSecret(ctx, r.Client, r.Scheme, target.instance, mut); err != nil {
			r.event(binding, corev1.EventTypeWarning, "BackendGrantFailed", err.Error())
			if statusErr := r.setBindingFailedStatus(ctx, req.NamespacedName, binding, "BackendGrantFailed", err.Error()); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: requeueBindingVerifyDelay}, nil
		}
	}

	// CSB-5 & CSB-9: live-verify backend access BEFORE publishing or declaring Ready.
	if err := r.bindingVerifier().VerifyAccess(ctx, target.probeTarget, cred.username, cred.password); err != nil {
		log.Info("waiting for Terzo backend to accept binding principal", "user", cred.username, "detail", err.Error())
		if statusErr := r.setBindingPendingStatus(ctx, req.NamespacedName, binding, target, cred.username,
			fmt.Sprintf("Waiting for backend access verification for principal %s: %v", cred.username, err)); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: requeueBindingVerifyDelay}, nil
	}

	// CSB-6: publish consumer-facing servicebinding.io Secret only after backend access succeeded.
	if err := r.publishConsumerSecret(ctx, binding, target, cred); err != nil {
		r.event(binding, corev1.EventTypeWarning, "PublishFailed", err.Error())
		if statusErr := r.setBindingFailedStatus(ctx, req.NamespacedName, binding, "PublishFailed", err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, err
	}
	r.clearPendingCred(req.NamespacedName)

	wasReady := binding.Status.Phase == databasev1alpha1.TerzoBindingPhaseReady
	if err := r.setBindingReadyStatus(ctx, req.NamespacedName, binding, target, cred, isRotation); err != nil {
		return ctrl.Result{}, err
	}
	if isRotation {
		r.event(binding, corev1.EventTypeNormal, "BindingRotated",
			fmt.Sprintf("Rotated credentials for principal %s (rotationGeneration=%d) and verified backend access",
				cred.username, binding.Spec.RotationGeneration))
	} else if !wasReady {
		r.event(binding, corev1.EventTypeNormal, "BindingGranted",
			fmt.Sprintf("Granted and verified Terzo principal %s (%s)", cred.username, target.effectiveRight))
		r.event(binding, corev1.EventTypeNormal, "BindingPublished",
			fmt.Sprintf("Published consumer binding Secret %s for %s", target.secretName, target.endpoint))
	}
	return ctrl.Result{}, nil
}

func (r *TerzoBindingReconciler) bindingVerifier() BindingVerifier {
	if r.Verifier != nil {
		return r.Verifier
	}
	return &FlightBindingVerifier{}
}

func (r *TerzoBindingReconciler) ensureBindingFinalizer(ctx context.Context, binding *databasev1alpha1.TerzoBinding) error {
	if controllerutil.ContainsFinalizer(binding, bindingCleanupFinalizer) {
		return nil
	}
	controllerutil.AddFinalizer(binding, bindingCleanupFinalizer)
	if err := r.Update(ctx, binding); err != nil {
		return fmt.Errorf("add binding cleanup finalizer: %w", err)
	}
	return nil
}

func bindingTypeOf(binding *databasev1alpha1.TerzoBinding) databasev1alpha1.TerzoBindingType {
	if binding.Spec.Type == "" {
		return databasev1alpha1.TerzoBindingTypeCredential
	}
	return binding.Spec.Type
}

func consumerSecretNameOf(binding *databasev1alpha1.TerzoBinding) string {
	if strings.TrimSpace(binding.Spec.SecretName) != "" {
		return strings.TrimSpace(binding.Spec.SecretName)
	}
	return binding.Name + "-binding"
}

func (r *TerzoBindingReconciler) validateBindingPrerequisites(
	ctx context.Context,
	binding *databasev1alpha1.TerzoBinding,
) (*resolvedBindingTarget, string, error) {
	bType := bindingTypeOf(binding)
	effectiveRights, err := resolveBindingRights(&binding.Spec)
	if err != nil {
		return nil, reasonPolicyRejected, err
	}

	instance := &databasev1alpha1.Terzo{}
	instKey := types.NamespacedName{Namespace: binding.Namespace, Name: binding.Spec.InstanceName}
	if err := r.Get(ctx, instKey, instance); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, reasonPrerequisiteMissing, fmt.Errorf("target Terzo instance %s is missing", binding.Spec.InstanceName)
		}
		return nil, reasonPrerequisiteMissing, fmt.Errorf("read Terzo instance %s: %w", binding.Spec.InstanceName, err)
	}
	if !instance.DeletionTimestamp.IsZero() {
		return nil, reasonPrerequisiteMissing, fmt.Errorf("target Terzo instance %s is terminating", instance.Name)
	}
	if instance.Spec.Suspended {
		return nil, reasonPrerequisiteMissing, fmt.Errorf("target Terzo instance %s is suspended", instance.Name)
	}
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady {
		return nil, reasonPrerequisiteMissing, fmt.Errorf("target Terzo instance %s is not Ready (phase=%s)", instance.Name, instance.Status.Phase)
	}
	if instance.Spec.TLSSecretName == "" {
		return nil, reasonPrerequisiteMissing, fmt.Errorf("target Terzo instance %s must configure spec.tlsSecretName for network-reachable service bindings", instance.Name)
	}

	tlsSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: instance.Spec.TLSSecretName}, tlsSecret); err != nil {
		return nil, reasonPrerequisiteMissing, fmt.Errorf("read target TLS secret %s: %w", instance.Spec.TLSSecretName, err)
	}
	tlsCA := tlsSecret.Data[bindingSecretCACertKey]
	if len(tlsCA) == 0 {
		tlsCA = tlsSecret.Data[corev1.TLSCertKey]
	}
	if len(tlsCA) == 0 {
		return nil, reasonPrerequisiteMissing, fmt.Errorf("target TLS secret %s is missing tls.crt/ca.crt", instance.Spec.TLSSecretName)
	}

	svcName := instance.Name
	if binding.Spec.EndpointMode == databasev1alpha1.TerzoBindingEndpointReadOnly {
		if !isHAEnabled(instance) && wantReadReplicas(instance) == 0 {
			return nil, reasonPrerequisiteMissing, fmt.Errorf("endpointMode=read-only requires highAvailability.enabled=true or spec.readReplicas > 0 on Terzo %s", instance.Name)
		}
		svcName = readReplicaName(instance)
	}
	port := flightPortOf(instance)
	scheme := flightScheme(instance)
	svcHost := fmt.Sprintf("%s.%s.svc", svcName, instance.Namespace)
	endpoint := fmt.Sprintf("%s://%s:%d", scheme, svcHost, port)

	return &resolvedBindingTarget{
		instance:       instance,
		bindingType:    bType,
		effectiveRight: effectiveRights,
		secretName:     consumerSecretNameOf(binding),
		svcHost:        svcHost,
		flightPort:     port,
		scheme:         scheme,
		endpoint:       endpoint,
		tlsCA:          tlsCA,
		probeTarget: BindingProbeTarget{
			Address:    fmt.Sprintf("%s:%d", svcHost, port),
			ServerName: svcHost,
			TLSCA:      tlsCA,
			UseTLS:     true,
		},
	}, "", nil
}

func (r *TerzoBindingReconciler) prepareBindingCredentials(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
	target *resolvedBindingTarget,
) (pendingBindingCredential, bool, bool, error) {
	if target.bindingType == databasev1alpha1.TerzoBindingTypeCredentialReference {
		return r.prepareReferencedCredentials(ctx, binding, target)
	}
	return r.prepareGeneratedCredentials(ctx, key, binding, target)
}

func (r *TerzoBindingReconciler) prepareReferencedCredentials(
	ctx context.Context,
	binding *databasev1alpha1.TerzoBinding,
	target *resolvedBindingTarget,
) (pendingBindingCredential, bool, bool, error) {
	if binding.Spec.CredentialsSecretRef == nil || strings.TrimSpace(binding.Spec.CredentialsSecretRef.Name) == "" {
		return pendingBindingCredential{}, false, false, fmt.Errorf("spec.credentialsSecretRef.name is required for credential-reference bindings")
	}
	refName := strings.TrimSpace(binding.Spec.CredentialsSecretRef.Name)
	refSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: refName}, refSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return pendingBindingCredential{}, false, false, fmt.Errorf("referenced credentials secret %s is missing", refName)
		}
		return pendingBindingCredential{}, false, false, fmt.Errorf("read referenced credentials secret %s: %w", refName, err)
	}
	username := strings.TrimSpace(string(refSecret.Data[bindingSecretUsernameKey]))
	password := string(refSecret.Data[bindingSecretPasswordKey])
	if err := validateTerzoUsername(username); err != nil {
		return pendingBindingCredential{}, false, false, fmt.Errorf("referenced secret %s invalid username: %w", refName, err)
	}
	if password == "" {
		return pendingBindingCredential{}, false, false, fmt.Errorf("referenced secret %s is missing non-empty password key", refName)
	}

	existingEntry, hasEntry := r.readManagedBindingEntry(ctx, target.instance, binding.Name)
	existingConsumer := &corev1.Secret{}
	consumerErr := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: target.secretName}, existingConsumer)
	sourceChanged := consumerErr != nil ||
		existingConsumer.Annotations == nil ||
		existingConsumer.Annotations[bindingSourceRVAnnotation] != refSecret.ResourceVersion

	if hasEntry && !sourceChanged {
		curUser, curHash, curRights := splitUsersLine(existingEntry)
		if curUser == username && curRights == target.effectiveRight {
			return pendingBindingCredential{
				username: username,
				password: password,
				hash:     curHash,
				rights:   target.effectiveRight,
				sourceRV: refSecret.ResourceVersion,
			}, false, false, nil
		}
		// Rights changed without password change -> keep existing hash.
		if curUser == username && curHash != "" {
			return pendingBindingCredential{
				username: username,
				password: password,
				hash:     curHash,
				rights:   target.effectiveRight,
				sourceRV: refSecret.ResourceVersion,
			}, true, false, nil
		}
	}

	hash, err := hashArgon2idPHC(password)
	if err != nil {
		return pendingBindingCredential{}, false, false, err
	}
	isRotation := hasEntry && consumerErr == nil && sourceChanged
	return pendingBindingCredential{
		username: username,
		password: password,
		hash:     hash,
		rights:   target.effectiveRight,
		sourceRV: refSecret.ResourceVersion,
	}, true, isRotation, nil
}

func (r *TerzoBindingReconciler) prepareGeneratedCredentials(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
	target *resolvedBindingTarget,
) (pendingBindingCredential, bool, bool, error) {
	wantRot := binding.Spec.RotationGeneration
	isRotation := binding.Status.Published && wantRot > binding.Status.ObservedRotationGeneration

	// Reuse in-flight pending credential across short backend-sync retries without regenerating password.
	if pending, ok := r.getPendingCred(key); ok && pending.rotationGeneration == wantRot {
		needsSync := pending.rights != target.effectiveRight
		if needsSync {
			pending.rights = target.effectiveRight
			r.setPendingCred(key, pending)
		}
		if _, hasEntry := r.readManagedBindingEntry(ctx, target.instance, binding.Name); !hasEntry {
			needsSync = true
		}
		return pending, needsSync, isRotation, nil
	}

	// Steady-state published binding with matching rotationGeneration: reuse existing Secret credentials.
	if !isRotation {
		existingConsumer := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: target.secretName}, existingConsumer); err == nil {
			user := string(existingConsumer.Data[bindingSecretUsernameKey])
			pw := string(existingConsumer.Data[bindingSecretPasswordKey])
			if user != "" && pw != "" {
				existingEntry, hasEntry := r.readManagedBindingEntry(ctx, target.instance, binding.Name)
				if hasEntry {
					curUser, curHash, curRights := splitUsersLine(existingEntry)
					if curUser == user && curHash != "" {
						return pendingBindingCredential{
							username:           user,
							password:           pw,
							hash:               curHash,
							rights:             target.effectiveRight,
							rotationGeneration: wantRot,
						}, curRights != target.effectiveRight, false, nil
					}
				}
				hash, hashErr := hashArgon2idPHC(pw)
				if hashErr != nil {
					return pendingBindingCredential{}, false, false, hashErr
				}
				return pendingBindingCredential{
					username:           user,
					password:           pw,
					hash:               hash,
					rights:             target.effectiveRight,
					rotationGeneration: wantRot,
				}, true, false, nil
			}
		}
	}

	// Generate fresh per-binding username (preserved across rotation) and 32-byte random password.
	username := binding.Status.Username
	if username == "" {
		username = generateBindingUsername(binding)
	}
	password, err := generateRandomPassword()
	if err != nil {
		return pendingBindingCredential{}, false, false, err
	}
	hash, err := hashArgon2idPHC(password)
	if err != nil {
		return pendingBindingCredential{}, false, false, err
	}
	cred := pendingBindingCredential{
		username:           username,
		password:           password,
		hash:               hash,
		rights:             target.effectiveRight,
		rotationGeneration: wantRot,
	}
	r.setPendingCred(key, cred)
	return cred, true, isRotation, nil
}

func (r *TerzoBindingReconciler) readManagedBindingEntry(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	bindingName string,
) (string, bool) {
	managed := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      managedUsersSecretName(instance.Name),
	}, managed)
	if err != nil {
		return "", false
	}
	raw, ok := managed.Data[bindingSecretEntryKey(bindingName)]
	if !ok || len(raw) == 0 {
		return "", false
	}
	return strings.TrimSpace(string(raw)), true
}

func splitUsersLine(line string) (string, string, string) {
	user, rest, ok := strings.Cut(line, ":")
	if !ok {
		return "", "", ""
	}
	hash, rights, _ := strings.Cut(rest, ":")
	return user, hash, rights
}

func (r *TerzoBindingReconciler) publishConsumerSecret(
	ctx context.Context,
	binding *databasev1alpha1.TerzoBinding,
	target *resolvedBindingTarget,
	cred pendingBindingCredential,
) error {
	data := map[string][]byte{
		bindingSecretTypeKey:     []byte(serviceBindingTypeValue),
		bindingSecretProviderKey: []byte(serviceBindingProviderName),
		bindingSecretHostKey:     []byte(target.svcHost),
		bindingSecretPortKey:     []byte(strconv.Itoa(int(target.flightPort))),
		bindingSecretSchemeKey:   []byte(target.scheme),
		bindingSecretURIKey:      []byte(target.endpoint),
		bindingSecretUsernameKey: []byte(cred.username),
		bindingSecretRightsKey:   []byte(target.effectiveRight),
	}
	if binding.Spec.Database != "" && binding.Spec.Database != "*" {
		data[bindingSecretDatabaseKey] = []byte(strings.ToUpper(binding.Spec.Database))
	}
	if len(target.tlsCA) > 0 {
		data[bindingSecretCACertKey] = target.tlsCA
	}
	if target.bindingType == databasev1alpha1.TerzoBindingTypeCredential {
		data[bindingSecretPasswordKey] = []byte(cred.password)
	} else if binding.Spec.CredentialsSecretRef != nil {
		data[bindingSecretCredRefKey] = []byte(binding.Spec.CredentialsSecretRef.Name)
	}

	annotations := map[string]string{}
	if cred.sourceRV != "" {
		annotations[bindingSourceRVAnnotation] = cred.sourceRV
	}

	secretKey := types.NamespacedName{Namespace: binding.Namespace, Name: target.secretName}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		sec := &corev1.Secret{}
		createNew := false
		if err := r.Get(ctx, secretKey, sec); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			createNew = true
			sec = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretKey.Name,
					Namespace: secretKey.Namespace,
				},
				Type: corev1.SecretTypeOpaque,
			}
		}
		sec.Labels = map[string]string{
			labelAppName:       serviceBindingTypeValue,
			labelAppInstance:   target.instance.Name,
			labelAppManagedBy:  fieldOwner,
			labelTerzoInstance: target.instance.Name,
		}
		if len(annotations) > 0 {
			if sec.Annotations == nil {
				sec.Annotations = map[string]string{}
			}
			for k, v := range annotations {
				sec.Annotations[k] = v
			}
		}
		sec.Data = data
		if err := controllerutil.SetControllerReference(binding, sec, r.Scheme); err != nil {
			return fmt.Errorf("set owner reference on binding consumer Secret: %w", err)
		}
		if createNew {
			return r.Create(ctx, sec)
		}
		return r.Update(ctx, sec)
	})
}

func (r *TerzoBindingReconciler) reconcileBindingDeletion(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(binding, bindingCleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	log := logf.FromContext(ctx).WithValues("terzobinding", key)

	// Capture credentials BEFORE deleting the consumer Secret so DSB-6 residual-access check can probe.
	username, password := r.resolveCredentialsForRevocation(ctx, key, binding)

	instance := &databasev1alpha1.Terzo{}
	instErr := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: binding.Spec.InstanceName}, instance)
	instanceAlive := instErr == nil && instance.DeletionTimestamp.IsZero() && !instance.Spec.Suspended &&
		instance.Status.Phase == databasev1alpha1.TerzoPhaseReady

	// DSB-3: remove principal from <instance>-managed-users if instance still exists.
	if instErr == nil {
		if err := syncManagedUsersSecret(ctx, r.Client, r.Scheme, instance, &managedUsersMutation{
			bindingName: binding.Name,
			deleteEntry: true,
		}); err != nil {
			r.event(binding, corev1.EventTypeWarning, "RevokeFailed", err.Error())
			if statusErr := r.setBindingRevokingStatus(ctx, key, binding, false, err.Error()); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: requeueBindingVerifyDelay}, nil
		}
	} else if !apierrors.IsNotFound(instErr) {
		return ctrl.Result{}, fmt.Errorf("read Terzo instance during unbind: %w", instErr)
	}

	// DSB-6: residual-access verification against live backend before releasing finalizer or Secret.
	if instanceAlive && username != "" && password != "" && instance.Spec.TLSSecretName != "" {
		probeTarget, probeErr := r.buildProbeTarget(ctx, binding, instance)
		if probeErr == nil {
			if err := r.bindingVerifier().VerifyRevoked(ctx, probeTarget, username, password); err != nil {
				log.Info("waiting for backend to reject revoked binding principal", "user", username, "detail", err.Error())
				if statusErr := r.setBindingRevokingStatus(ctx, key, binding, false, err.Error()); statusErr != nil {
					return ctrl.Result{}, statusErr
				}
				return ctrl.Result{RequeueAfter: requeueBindingVerifyDelay}, nil
			}
		}
	}

	// DSB-5: delete consumer-facing binding Secret after backend revocation is proven.
	consumerSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      consumerSecretNameOf(binding),
			Namespace: binding.Namespace,
		},
	}
	if err := r.Delete(ctx, consumerSecret); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("delete binding consumer Secret: %w", err)
	}
	r.clearPendingCred(key)

	if err := r.setBindingRevokingStatus(ctx, key, binding, true,
		fmt.Sprintf("Revoked principal %s and removed consumer Secret %s", username, consumerSecretNameOf(binding))); err != nil {
		return ctrl.Result{}, err
	}
	r.event(binding, corev1.EventTypeNormal, "BindingRevoked",
		fmt.Sprintf("Revoked backend access for %s and cleaned up Secret %s", username, consumerSecretNameOf(binding)))

	// Re-fetch latest resourceVersion before removing finalizer.
	latest := &databasev1alpha1.TerzoBinding{}
	if err := r.Get(ctx, key, latest); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	controllerutil.RemoveFinalizer(latest, bindingCleanupFinalizer)
	if err := r.Update(ctx, latest); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove binding cleanup finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *TerzoBindingReconciler) resolveCredentialsForRevocation(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
) (string, string) {
	if pending, ok := r.getPendingCred(key); ok {
		return pending.username, pending.password
	}
	if bindingTypeOf(binding) == databasev1alpha1.TerzoBindingTypeCredentialReference &&
		binding.Spec.CredentialsSecretRef != nil {
		refSec := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: binding.Spec.CredentialsSecretRef.Name}, refSec); err == nil {
			return strings.TrimSpace(string(refSec.Data[bindingSecretUsernameKey])), string(refSec.Data[bindingSecretPasswordKey])
		}
	}
	sec := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: consumerSecretNameOf(binding)}, sec); err == nil {
		return string(sec.Data[bindingSecretUsernameKey]), string(sec.Data[bindingSecretPasswordKey])
	}
	return binding.Status.Username, ""
}

func (r *TerzoBindingReconciler) buildProbeTarget(
	ctx context.Context,
	binding *databasev1alpha1.TerzoBinding,
	instance *databasev1alpha1.Terzo,
) (BindingProbeTarget, error) {
	tlsSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: instance.Spec.TLSSecretName}, tlsSecret); err != nil {
		return BindingProbeTarget{}, err
	}
	tlsCA := tlsSecret.Data[bindingSecretCACertKey]
	if len(tlsCA) == 0 {
		tlsCA = tlsSecret.Data[corev1.TLSCertKey]
	}
	svcName := instance.Name
	if binding.Spec.EndpointMode == databasev1alpha1.TerzoBindingEndpointReadOnly {
		svcName = readReplicaName(instance)
	}
	svcHost := fmt.Sprintf("%s.%s.svc", svcName, instance.Namespace)
	return BindingProbeTarget{
		Address:    fmt.Sprintf("%s:%d", svcHost, flightPortOf(instance)),
		ServerName: svcHost,
		TLSCA:      tlsCA,
		UseTLS:     true,
	}, nil
}

func (r *TerzoBindingReconciler) getPendingCred(key types.NamespacedName) (pendingBindingCredential, bool) {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	if r.pendingCreds == nil {
		return pendingBindingCredential{}, false
	}
	c, ok := r.pendingCreds[key]
	return c, ok
}

func (r *TerzoBindingReconciler) setPendingCred(key types.NamespacedName, cred pendingBindingCredential) {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	if r.pendingCreds == nil {
		r.pendingCreds = map[types.NamespacedName]pendingBindingCredential{}
	}
	r.pendingCreds[key] = cred
}

func (r *TerzoBindingReconciler) clearPendingCred(key types.NamespacedName) {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	delete(r.pendingCreds, key)
}

func (r *TerzoBindingReconciler) setBindingPendingStatus(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
	target *resolvedBindingTarget,
	username, message string,
) error {
	return r.updateBindingStatus(ctx, key, func(status *databasev1alpha1.TerzoBindingStatus) {
		status.ObservedGeneration = binding.Generation
		status.Phase = databasev1alpha1.TerzoBindingPhasePending
		status.BindingType = target.bindingType
		status.Username = username
		status.EffectiveRights = target.effectiveRight
		status.Endpoint = target.endpoint
		status.BackendGranted = false
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: reasonBackendSyncPending, Message: message, ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue,
			Reason: reasonBackendSyncPending, Message: message, ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "Waiting for backend credential sync", ObservedGeneration: binding.Generation,
		})
	})
}

func (r *TerzoBindingReconciler) setBindingReadyStatus(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
	target *resolvedBindingTarget,
	cred pendingBindingCredential,
	rotated bool,
) error {
	return r.updateBindingStatus(ctx, key, func(status *databasev1alpha1.TerzoBindingStatus) {
		status.ObservedGeneration = binding.Generation
		status.Phase = databasev1alpha1.TerzoBindingPhaseReady
		status.BindingType = target.bindingType
		status.Username = cred.username
		status.EffectiveRights = target.effectiveRight
		status.SecretName = target.secretName
		status.Binding = &databasev1alpha1.TerzoProvisionedServiceBinding{Name: target.secretName}
		status.Endpoint = target.endpoint
		status.BackendGranted = true
		status.Published = true
		status.Revoked = false
		status.ObservedRotationGeneration = binding.Spec.RotationGeneration
		if status.RotatedAt == nil || rotated {
			now := metav1.Now()
			status.RotatedAt = &now
		}
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionTrue,
			Reason: reasonBindingReady, Message: fmt.Sprintf("Binding verified against %s and published to Secret %s", target.endpoint, target.secretName),
			ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "Binding converged", ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "No policy or backend failure detected", ObservedGeneration: binding.Generation,
		})
	})
}

func (r *TerzoBindingReconciler) setBindingFailedStatus(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
	reason, message string,
) error {
	return r.updateBindingStatus(ctx, key, func(status *databasev1alpha1.TerzoBindingStatus) {
		status.ObservedGeneration = binding.Generation
		status.Phase = databasev1alpha1.TerzoBindingPhaseFailed
		status.BindingType = bindingTypeOf(binding)
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: reason, Message: message, ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: "Blocked", Message: message, ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
			Reason: reason, Message: message, ObservedGeneration: binding.Generation,
		})
	})
}

func (r *TerzoBindingReconciler) setBindingRevokingStatus(
	ctx context.Context,
	key types.NamespacedName,
	binding *databasev1alpha1.TerzoBinding,
	revoked bool,
	message string,
) error {
	return r.updateBindingStatus(ctx, key, func(status *databasev1alpha1.TerzoBindingStatus) {
		status.ObservedGeneration = binding.Generation
		status.Phase = databasev1alpha1.TerzoBindingPhaseRevoking
		status.Revoked = revoked
		if revoked {
			status.BackendGranted = false
			status.Published = false
		}
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: reasonRevocationPending, Message: message, ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue,
			Reason: reasonRevocationPending, Message: message, ObservedGeneration: binding.Generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "Revoking binding", ObservedGeneration: binding.Generation,
		})
	})
}

func (r *TerzoBindingReconciler) updateBindingStatus(
	ctx context.Context,
	key types.NamespacedName,
	mutate func(*databasev1alpha1.TerzoBindingStatus),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &databasev1alpha1.TerzoBinding{}
		if err := r.Get(ctx, key, current); err != nil {
			return client.IgnoreNotFound(err)
		}
		before := current.Status.DeepCopy()
		mutate(&current.Status)
		if reflect.DeepEqual(before, &current.Status) {
			return nil
		}
		return r.Status().Update(ctx, current)
	})
}

func (r *TerzoBindingReconciler) event(binding *databasev1alpha1.TerzoBinding, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(binding, nil, eventType, reason, "Reconcile", "%s", message)
	}
}

func (r *TerzoBindingReconciler) requestsForTerzo(ctx context.Context, object client.Object) []reconcile.Request {
	list := &databasev1alpha1.TerzoBindingList{}
	if err := r.List(ctx, list, client.InNamespace(object.GetNamespace())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0)
	for i := range list.Items {
		if list.Items[i].Spec.InstanceName == object.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name},
			})
		}
	}
	return requests
}

func (r *TerzoBindingReconciler) requestsForCredentialsSecret(ctx context.Context, object client.Object) []reconcile.Request {
	list := &databasev1alpha1.TerzoBindingList{}
	if err := r.List(ctx, list, client.InNamespace(object.GetNamespace())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0)
	for i := range list.Items {
		ref := list.Items[i].Spec.CredentialsSecretRef
		if ref != nil && ref.Name == object.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name},
			})
		}
	}
	return requests
}

// SetupWithManager sets up the TerzoBinding controller with the Manager.
func (r *TerzoBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&databasev1alpha1.TerzoBinding{}).
		Owns(&corev1.Secret{}).
		Watches(&databasev1alpha1.Terzo{}, handler.EnqueueRequestsFromMapFunc(r.requestsForTerzo)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requestsForCredentialsSecret)).
		Named("terzobinding").
		Complete(r)
}
