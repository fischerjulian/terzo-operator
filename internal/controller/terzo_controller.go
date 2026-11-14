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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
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
	fieldOwner                     = "terzo-operator"
	secretHashAnnotation           = "database.terzo.io/secret-hash"
	dataVolumeName                 = "data"
	tmpVolumeName                  = "tmp"
	usersVolumeName                = "users"
	tlsVolumeName                  = "tls"
	defaultFlightPort        int32 = 50051
	defaultSecondoPort       int32 = 1234
	requeuePrerequisiteDelay       = 30 * time.Second
	requeueWorkloadDelay           = 10 * time.Second
	requeueProgressDelay           = 5 * time.Second
	reasonInstanceSuspended        = "InstanceSuspended"
)

// TerzoReconciler reconciles a Terzo object.
type TerzoReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups=database.terzo.io,resources=terzoes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzoes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzoes/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives one Terzo instance toward its declared state.
//
// Pre-conditions: the Terzo CR has passed structural API validation and every
// referenced authentication or TLS Secret exists in the same namespace with
// non-empty required keys (users.txt, tls.crt, tls.key).
// Post-conditions: the CR owns one client Service, one headless Service, and
// one StatefulSet (replicas=1 when active, replicas=0 when spec.suspended=true
// with durable PVC retained), and status.phase / status.conditions truthfully
// report Ready, Progressing, Suspended, or Degraded.
// Invariants: user-owned spec is never mutated, child resource names are
// deterministic, Secret data bytes are never hashed or logged, and status
// updates are wrapped in retry.RetryOnConflict.
// Reconcile-trigger conditions: Terzo CR create/update/delete, owned
// StatefulSet or Service changes, or referenced Secret changes.
func (r *TerzoReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("terzo", req.NamespacedName)
	instance := &databasev1alpha1.Terzo{}
	if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	secretHash, err := r.validateReferencedSecrets(ctx, instance)
	if err != nil {
		log.Info("reconciliation blocked by invalid prerequisite", "reason", err.Error())
		if !hasDegradedReasonAndMessage(instance.Status.Conditions, reasonPrerequisiteMissing, err.Error()) {
			r.event(instance, corev1.EventTypeWarning, reasonPrerequisiteMissing, err.Error())
		}
		statusErr := r.setBlockedStatus(ctx, req.NamespacedName, instance.Generation, err.Error())
		if statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
	}

	resources := []client.Object{
		r.desiredHeadlessService(instance),
		r.desiredClientService(instance),
		r.desiredStatefulSet(instance, secretHash),
	}
	for _, object := range resources {
		if err := controllerutil.SetControllerReference(instance, object, r.Scheme); err != nil {
			return ctrl.Result{}, fmt.Errorf("set owner reference on %T: %w", object, err)
		}
		applyConfiguration, err := applyConfigurationFor(object)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Apply(ctx, applyConfiguration, client.ForceOwnership, client.FieldOwner(fieldOwner)); err != nil {
			r.event(instance, corev1.EventTypeWarning, "ApplyFailed", err.Error())
			return ctrl.Result{}, fmt.Errorf("apply %T %s/%s: %w", object, object.GetNamespace(), object.GetName(), err)
		}
	}

	statefulSet := &appsv1.StatefulSet{}
	if err := r.Get(ctx, req.NamespacedName, statefulSet); err != nil {
		return ctrl.Result{}, fmt.Errorf("read reconciled StatefulSet: %w", err)
	}

	if instance.Spec.Suspended {
		suspended := isStatefulSetSuspended(statefulSet)
		wasSuspended := instance.Status.Phase == databasev1alpha1.TerzoPhaseSuspended
		if err := r.setSuspendedStatus(ctx, req.NamespacedName, instance, statefulSet.Status.ReadyReplicas, suspended); err != nil {
			return ctrl.Result{}, err
		}
		if suspended {
			if !wasSuspended {
				r.event(instance, corev1.EventTypeNormal, reasonInstanceSuspended, "Terzo workload is suspended at zero replicas with PVC retained")
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: requeueWorkloadDelay}, nil
	}

	ready := isStatefulSetReady(statefulSet, instance.Spec.Image)
	wasReadyOnImage := instance.Status.Phase == databasev1alpha1.TerzoPhaseReady && instance.Status.EffectiveImage == instance.Spec.Image
	if err := r.setConvergedStatus(ctx, req.NamespacedName, instance, statefulSet.Status.ReadyReplicas, ready); err != nil {
		return ctrl.Result{}, err
	}

	if ready {
		if !wasReadyOnImage {
			r.event(instance, corev1.EventTypeNormal, "Ready", "Terzo workload reports one ready replica")
		}
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: requeueWorkloadDelay}, nil
}

func isStatefulSetReady(statefulSet *appsv1.StatefulSet, desiredImage string) bool {
	return statefulSet.Spec.Replicas != nil &&
		*statefulSet.Spec.Replicas == 1 &&
		len(statefulSet.Spec.Template.Spec.Containers) > 0 &&
		statefulSet.Spec.Template.Spec.Containers[0].Image == desiredImage &&
		statefulSet.Status.ObservedGeneration >= statefulSet.Generation &&
		statefulSet.Status.ReadyReplicas == 1 &&
		statefulSet.Status.CurrentReplicas == 1 &&
		(statefulSet.Status.UpdateRevision == "" || statefulSet.Status.CurrentRevision == statefulSet.Status.UpdateRevision)
}

func isStatefulSetSuspended(statefulSet *appsv1.StatefulSet) bool {
	return statefulSet.Spec.Replicas != nil &&
		*statefulSet.Spec.Replicas == 0 &&
		statefulSet.Status.ObservedGeneration >= statefulSet.Generation &&
		statefulSet.Status.Replicas == 0 &&
		statefulSet.Status.ReadyReplicas == 0
}

func (r *TerzoReconciler) validateReferencedSecrets(ctx context.Context, instance *databasev1alpha1.Terzo) (string, error) {
	checks := []struct {
		name string
		keys []string
	}{
		{name: instance.Spec.UsersSecretName, keys: []string{"users.txt"}},
		{name: instance.Spec.TLSSecretName, keys: []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey}},
	}

	hasher := sha256.New()
	hasSecret := false
	for _, check := range checks {
		if check.name == "" {
			continue
		}
		hasSecret = true
		secret := &corev1.Secret{}
		key := types.NamespacedName{Namespace: instance.Namespace, Name: check.name}
		if err := r.Get(ctx, key, secret); err != nil {
			if apierrors.IsNotFound(err) {
				return "", fmt.Errorf("secret %s is missing", check.name)
			}
			return "", fmt.Errorf("read Secret %s: %w", check.name, err)
		}
		for _, requiredKey := range check.keys {
			if len(secret.Data[requiredKey]) == 0 {
				return "", fmt.Errorf("secret %s must contain non-empty key %s", check.name, requiredKey)
			}
		}
		for _, part := range []string{secret.Name, string(secret.UID), secret.ResourceVersion} {
			_, _ = hasher.Write([]byte(part))
			_, _ = hasher.Write([]byte{0})
		}
	}
	if !hasSecret {
		return "", nil
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func (r *TerzoReconciler) desiredHeadlessService(instance *databasev1alpha1.Terzo) *corev1.Service {
	labels := labelsFor(instance)
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: headlessServiceName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			ClusterIP:  corev1.ClusterIPNone,
			ClusterIPs: []string{corev1.ClusterIPNone},
			Selector:   labels,
			Ports:      servicePorts(instance),
		},
	}
}

func (r *TerzoReconciler) desiredClientService(instance *databasev1alpha1.Terzo) *corev1.Service {
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: instance.Name, Namespace: instance.Namespace, Labels: labelsFor(instance)},
		Spec: corev1.ServiceSpec{
			Type:     serviceType(instance),
			Selector: labelsFor(instance),
			Ports:    servicePorts(instance),
		},
	}
}

func (r *TerzoReconciler) desiredStatefulSet(instance *databasev1alpha1.Terzo, secretHash string) *appsv1.StatefulSet {
	labels := labelsFor(instance)
	var podAnnotations map[string]string
	if secretHash != "" {
		podAnnotations = map[string]string{
			secretHashAnnotation: secretHash,
		}
	}
	replicas := int32(1)
	if instance.Spec.Suspended {
		replicas = 0
	}
	nonRootUser := int64(65532)
	readOnlyRoot := true
	allowPrivilegeEscalation := false
	runAsNonRoot := true
	fsGroupChangePolicy := corev1.FSGroupChangeOnRootMismatch
	automountToken := false
	terminationGracePeriod := int64(30)
	flightPort, secondoPort := ports(instance)

	container := corev1.Container{
		Name:            "terzo",
		Image:           instance.Spec.Image,
		ImagePullPolicy: pullPolicy(instance),
		Args: []string{
			"--db-dir", "/var/lib/terzo",
			"--flight", flightAddress(instance, flightPort),
			"--server", fmt.Sprintf("127.0.0.1:%d", secondoPort),
		},
		Ports: []corev1.ContainerPort{
			{Name: "flight", ContainerPort: flightPort, Protocol: corev1.ProtocolTCP},
			{Name: "secondo", ContainerPort: secondoPort, Protocol: corev1.ProtocolTCP},
		},
		Resources: effectiveResources(instance),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			ReadOnlyRootFilesystem:   &readOnlyRoot,
			RunAsNonRoot:             &runAsNonRoot,
			RunAsUser:                &nonRootUser,
			RunAsGroup:               &nonRootUser,
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: dataVolumeName, MountPath: "/var/lib/terzo"},
			{Name: tmpVolumeName, MountPath: "/tmp"},
		},
		ReadinessProbe: tcpProbe(flightPort, 5, 5),
		LivenessProbe:  tcpProbe(flightPort, 15, 10),
	}

	volumes := []corev1.Volume{{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	if instance.Spec.UsersSecretName != "" {
		container.Args = append(container.Args, "--users", "/etc/terzo/users/users.txt")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: usersVolumeName, MountPath: "/etc/terzo/users", ReadOnly: true})
		volumes = append(volumes, secretVolume(usersVolumeName, instance.Spec.UsersSecretName))
	}
	if instance.Spec.TLSSecretName != "" {
		container.Args = append(container.Args,
			"--tls-cert", "/etc/terzo/tls/tls.crt",
			"--tls-key", "/etc/terzo/tls/tls.key",
		)
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: tlsVolumeName, MountPath: "/etc/terzo/tls", ReadOnly: true})
		volumes = append(volumes, secretVolume(tlsVolumeName, instance.Spec.TLSSecretName))
	}

	return &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "StatefulSet"},
		ObjectMeta: metav1.ObjectMeta{Name: instance.Name, Namespace: instance.Namespace, Labels: labels},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: headlessServiceName(instance),
			Replicas:    &replicas,
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: retentionPolicy(instance),
				WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: &automountToken,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:        &runAsNonRoot,
						RunAsUser:           &nonRootUser,
						RunAsGroup:          &nonRootUser,
						FSGroup:             &nonRootUser,
						FSGroupChangePolicy: &fsGroupChangePolicy,
						SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers:                    []corev1.Container{container},
					Volumes:                       volumes,
					TerminationGracePeriodSeconds: &terminationGracePeriod,
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: dataVolumeName, Labels: labels},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: instance.Spec.Storage.StorageClassName,
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceStorage: storageSize(instance),
					}},
				},
			}},
		},
	}
}

func (r *TerzoReconciler) setBlockedStatus(ctx context.Context, key types.NamespacedName, generation int64, message string) error {
	return r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoPhaseDegraded
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: reasonPrerequisiteMissing, Message: message, ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: "Blocked", Message: message, ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
			Reason: reasonPrerequisiteMissing, Message: message, ObservedGeneration: generation,
		})
	})
}

func (r *TerzoReconciler) setSuspendedStatus(ctx context.Context, key types.NamespacedName, instance *databasev1alpha1.Terzo, readyReplicas int32, suspended bool) error {
	return r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
		flightPort, secondoPort := ports(instance)
		status.ObservedGeneration = instance.Generation
		status.ServiceName = instance.Name
		status.FlightEndpoint = fmt.Sprintf("%s://%s.%s.svc:%d", flightScheme(instance), instance.Name, instance.Namespace, flightPort)
		status.SecondoEndpoint = fmt.Sprintf("tcp://%s.%s.svc:%d", instance.Name, instance.Namespace, secondoPort)
		if status.EffectiveImage == "" {
			status.EffectiveImage = instance.Spec.Image
		}

		if suspended {
			status.Phase = databasev1alpha1.TerzoPhaseSuspended
			status.ReadyReplicas = 0
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: reasonInstanceSuspended, Message: "The Terzo instance is intentionally suspended with zero replicas", ObservedGeneration: instance.Generation})
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: "Suspended", Message: "The StatefulSet is scaled to zero replicas with durable PVC retained", ObservedGeneration: instance.Generation})
		} else {
			status.Phase = databasev1alpha1.TerzoPhaseProgressing
			status.ReadyReplicas = readyReplicas
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: reasonInstanceSuspended, Message: "The Terzo instance is scaling down to zero replicas", ObservedGeneration: instance.Generation})
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: "Suspending", Message: "Scaling the StatefulSet down to zero replicas", ObservedGeneration: instance.Generation})
		}
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse, Reason: reasonAsExpected, Message: "No blocking prerequisite or apply failure is known", ObservedGeneration: instance.Generation})
	})
}

func (r *TerzoReconciler) setConvergedStatus(ctx context.Context, key types.NamespacedName, instance *databasev1alpha1.Terzo, readyReplicas int32, ready bool) error {
	return r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
		flightPort, secondoPort := ports(instance)
		status.ObservedGeneration = instance.Generation
		status.ReadyReplicas = readyReplicas
		status.ServiceName = instance.Name
		status.FlightEndpoint = fmt.Sprintf("%s://%s.%s.svc:%d", flightScheme(instance), instance.Name, instance.Namespace, flightPort)
		status.SecondoEndpoint = fmt.Sprintf("tcp://%s.%s.svc:%d", instance.Name, instance.Namespace, secondoPort)
		if ready || status.EffectiveImage == "" {
			status.EffectiveImage = instance.Spec.Image
		}

		if ready {
			status.Phase = databasev1alpha1.TerzoPhaseReady
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionTrue, Reason: "WorkloadReady", Message: "The StatefulSet reports one ready replica", ObservedGeneration: instance.Generation})
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: "Reconciled", Message: "The desired workload is reconciled", ObservedGeneration: instance.Generation})
		} else {
			status.Phase = databasev1alpha1.TerzoPhaseProgressing
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: "WorkloadNotReady", Message: "Waiting for the StatefulSet replica to become ready", ObservedGeneration: instance.Generation})
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: "Reconciling", Message: "The workload has been applied and is converging", ObservedGeneration: instance.Generation})
		}
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse, Reason: reasonAsExpected, Message: "No blocking prerequisite or apply failure is known", ObservedGeneration: instance.Generation})
	})
}

func (r *TerzoReconciler) updateStatus(ctx context.Context, key types.NamespacedName, mutate func(*databasev1alpha1.TerzoStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &databasev1alpha1.Terzo{}
		if err := r.Get(ctx, key, current); err != nil {
			return err
		}
		before := current.Status.DeepCopy()
		mutate(&current.Status)
		if reflect.DeepEqual(before, &current.Status) {
			return nil
		}
		return r.Status().Update(ctx, current)
	})
}

func (r *TerzoReconciler) event(instance *databasev1alpha1.Terzo, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(instance, nil, eventType, reason, reason, "%s", message)
	}
}

func applyConfigurationFor(object client.Object) (runtime.ApplyConfiguration, error) {
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil, fmt.Errorf("encode apply configuration for %T: %w", object, err)
	}

	var configuration runtime.ApplyConfiguration
	switch object.(type) {
	case *appsv1.StatefulSet:
		configuration = &applyappsv1.StatefulSetApplyConfiguration{}
	case *corev1.Service:
		configuration = &applycorev1.ServiceApplyConfiguration{}
	default:
		return nil, fmt.Errorf("no apply configuration registered for %T", object)
	}
	if err := json.Unmarshal(encoded, configuration); err != nil {
		return nil, fmt.Errorf("decode apply configuration for %T: %w", object, err)
	}
	return configuration, nil
}

func (r *TerzoReconciler) requestsForSecret(ctx context.Context, object client.Object) []reconcile.Request {
	secret, ok := object.(*corev1.Secret)
	if !ok {
		return nil
	}
	instances := &databasev1alpha1.TerzoList{}
	if err := r.List(ctx, instances, client.InNamespace(secret.Namespace)); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0)
	for i := range instances.Items {
		instance := &instances.Items[i]
		if instance.Spec.UsersSecretName == secret.Name || instance.Spec.TLSSecretName == secret.Name {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(instance)})
		}
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *TerzoReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&databasev1alpha1.Terzo{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requestsForSecret)).
		Named("terzo").
		Complete(r)
}

func labelsFor(instance *databasev1alpha1.Terzo) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "terzo",
		"app.kubernetes.io/instance":   instance.Name,
		"app.kubernetes.io/managed-by": "terzo-operator",
		"database.terzo.io/instance":   instance.Name,
	}
}

func headlessServiceName(instance *databasev1alpha1.Terzo) string { return instance.Name + "-headless" }

func ports(instance *databasev1alpha1.Terzo) (int32, int32) {
	flightPort := instance.Spec.FlightPort
	if flightPort == 0 {
		flightPort = defaultFlightPort
	}
	secondoPort := instance.Spec.SecondoPort
	if secondoPort == 0 {
		secondoPort = defaultSecondoPort
	}
	return flightPort, secondoPort
}

func servicePorts(instance *databasev1alpha1.Terzo) []corev1.ServicePort {
	flightPort, secondoPort := ports(instance)
	return []corev1.ServicePort{
		{Name: "flight", Port: flightPort, Protocol: corev1.ProtocolTCP},
		{Name: "secondo", Port: secondoPort, Protocol: corev1.ProtocolTCP},
	}
}

func pullPolicy(instance *databasev1alpha1.Terzo) corev1.PullPolicy {
	if instance.Spec.ImagePullPolicy == "" {
		return corev1.PullIfNotPresent
	}
	return instance.Spec.ImagePullPolicy
}

func serviceType(instance *databasev1alpha1.Terzo) corev1.ServiceType {
	if instance.Spec.Service.Type == "" {
		return corev1.ServiceTypeClusterIP
	}
	return instance.Spec.Service.Type
}

func storageSize(instance *databasev1alpha1.Terzo) resource.Quantity {
	if instance.Spec.Storage.Size.IsZero() {
		return resource.MustParse("10Gi")
	}
	return instance.Spec.Storage.Size.DeepCopy()
}

func retentionPolicy(instance *databasev1alpha1.Terzo) appsv1.PersistentVolumeClaimRetentionPolicyType {
	if instance.Spec.Storage.RetentionPolicy == "" {
		return appsv1.RetainPersistentVolumeClaimRetentionPolicyType
	}
	return instance.Spec.Storage.RetentionPolicy
}

func effectiveResources(instance *databasev1alpha1.Terzo) corev1.ResourceRequirements {
	resources := *instance.Spec.Resources.DeepCopy()
	if resources.Requests == nil {
		resources.Requests = corev1.ResourceList{}
	}
	if resources.Limits == nil {
		resources.Limits = corev1.ResourceList{}
	}
	if _, ok := resources.Requests[corev1.ResourceCPU]; !ok {
		resources.Requests[corev1.ResourceCPU] = resource.MustParse("100m")
	}
	if _, ok := resources.Requests[corev1.ResourceMemory]; !ok {
		resources.Requests[corev1.ResourceMemory] = resource.MustParse("256Mi")
	}
	if _, ok := resources.Limits[corev1.ResourceCPU]; !ok {
		resources.Limits[corev1.ResourceCPU] = resource.MustParse("1")
	}
	if _, ok := resources.Limits[corev1.ResourceMemory]; !ok {
		resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
	}
	return resources
}

func secretVolume(volumeName, secretName string) corev1.Volume {
	return corev1.Volume{Name: volumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secretName}}}
}

func tcpProbe(port int32, initialDelay, period int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:        corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstrFromInt32(port)}},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
		TimeoutSeconds:      2,
		FailureThreshold:    6,
	}
}

func intstrFromInt32(value int32) intstr.IntOrString { return intstr.FromInt32(value) }

func flightAddress(instance *databasev1alpha1.Terzo, flightPort int32) string {
	if instance.Spec.UsersSecretName != "" && instance.Spec.TLSSecretName != "" {
		return fmt.Sprintf("0.0.0.0:%d", flightPort)
	}
	return fmt.Sprintf("127.0.0.1:%d", flightPort)
}

func flightScheme(instance *databasev1alpha1.Terzo) string {
	if instance.Spec.TLSSecretName != "" {
		return "grpc+tls"
	}
	return "grpc"
}
