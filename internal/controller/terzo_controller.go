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
	"math"
	"reflect"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	applypolicyv1 "k8s.io/client-go/applyconfigurations/policy/v1"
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
	tmpMountPath                   = "/tmp"
	usersVolumeName                = "users"
	usersMountPath                 = "/etc/terzo/users"
	usersSecretKey                 = "users.txt"
	tlsVolumeName                  = "tls"
	tlsMountPath                   = "/etc/terzo/tls"
	appsV1APIVersion               = "apps/v1"
	kindService                    = "Service"
	kindDeployment                 = "Deployment"
	flagDBDir                      = "--db-dir"
	flagFlight                     = "--flight"
	flightPortName                 = "flight"
	dropAllCapability              = "ALL"
	defaultFlightPort        int32 = 50051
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
	HAProber HARoleProber
	// Now returns the current wall-clock time; injectable for deterministic MWM tests.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=database.terzo.io,resources=terzoes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzoes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzoes/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;patch;update;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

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
	instance := &databasev1alpha1.Terzo{}
	if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	now := r.currentTime().UTC()
	if handled, delRes, delErr := r.reconcileDeletionProtection(ctx, req.NamespacedName, instance, now); handled || delErr != nil {
		return delRes, delErr
	}

	secretHash, blockedResult, err := r.checkPrerequisites(ctx, req.NamespacedName, instance)
	if err != nil {
		return ctrl.Result{}, err
	}
	if blockedResult != nil {
		return *blockedResult, nil
	}

	if pvcBlocked, err := r.checkRetainedPVCGuard(ctx, req.NamespacedName, instance); err != nil {
		return ctrl.Result{}, err
	} else if pvcBlocked != nil {
		return *pvcBlocked, nil
	}

	bootstrapPlan, bootBlockReason, bootBlockMsg, err := r.resolveBootstrapPlan(ctx, instance)
	if err != nil {
		return ctrl.Result{}, err
	}
	if bootBlockReason != "" {
		return r.blockBootstrap(ctx, req.NamespacedName, instance, bootBlockReason, bootBlockMsg)
	}

	useManagedUsers, err := r.ensureManagedUsers(ctx, instance)
	if err != nil {
		return ctrl.Result{}, err
	}

	maintDec, err := r.evaluateMaintenanceGate(ctx, instance, secretHash, useManagedUsers, bootstrapPlan, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !maintDec.deferred {
		if err := r.applyDesiredResources(ctx, instance, secretHash, useManagedUsers, bootstrapPlan); err != nil {
			return ctrl.Result{}, err
		}
	}

	drFailover, err := r.reconcileDRFailover(ctx, instance, now)
	if err != nil {
		return ctrl.Result{}, err
	}

	haMode := isHAEnabled(instance)
	readyReadReplicas, err := r.observeReadReplicaCount(ctx, instance, haMode)
	if err != nil {
		return ctrl.Result{}, err
	}
	readyWorkers, err := r.observeWorkerCount(ctx, instance)
	if err != nil {
		return ctrl.Result{}, err
	}
	studioReady, err := r.observeStudioReady(ctx, instance)
	if err != nil {
		return ctrl.Result{}, err
	}

	statefulSet := &appsv1.StatefulSet{}
	if err := r.Get(ctx, req.NamespacedName, statefulSet); err != nil {
		return ctrl.Result{}, fmt.Errorf("read reconciled StatefulSet: %w", err)
	}

	if instance.Spec.Suspended {
		drEval := r.evaluateDisasterRecovery(ctx, instance, instance.Status.Archive, drFailover, now)
		bootEval, bootErr := r.evaluateBootstrap(ctx, instance, bootstrapPlan, false, now)
		if bootErr != nil {
			return ctrl.Result{}, bootErr
		}
		return r.reconcileSuspended(ctx, req.NamespacedName, instance, statefulSet, readyReadReplicas, readyWorkers, maintDec, drEval, bootEval)
	}

	var obs haObservedState
	witnessReady := true
	if haMode {
		obs, err = r.reconcileHARolesAndUpgrade(ctx, instance, statefulSet)
		if err != nil {
			return ctrl.Result{}, err
		}
		readyReadReplicas = clampIntToInt32(len(obs.standbyPods))
		witnessReady, err = r.isWitnessReady(ctx, instance)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	archiveStatus := effectiveArchiveStatus(instance, obs)
	drEval := r.evaluateDisasterRecovery(ctx, instance, archiveStatus, drFailover, now)

	targetImage := instance.Spec.Image
	if maintDec.deferred && maintDec.runningImage != "" {
		targetImage = maintDec.runningImage
	}
	ready := r.isWorkloadReadyForImage(instance, statefulSet, targetImage, witnessReady, obs)
	bootEval, err := r.evaluateBootstrap(ctx, instance, bootstrapPlan, ready, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	wasReadyOnImage := instance.Status.Phase == databasev1alpha1.TerzoPhaseReady && instance.Status.EffectiveImage == targetImage
	if err := r.setConvergedStatus(ctx, req.NamespacedName, instance, statefulSet.Status.ReadyReplicas, readyReadReplicas, readyWorkers, studioReady, ready, obs, maintDec, drEval, bootEval, targetImage); err != nil {
		return ctrl.Result{}, err
	}

	return r.reconcileResult(instance, statefulSet, obs, haMode, ready, wasReadyOnImage, maintDec, drEval, bootEval, now), nil
}

func (r *TerzoReconciler) currentTime() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *TerzoReconciler) evaluateMaintenanceGate(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	secretHash string,
	useManagedUsers bool,
	bootstrapPlan *resolvedBootstrapPlan,
	now time.Time,
) (maintenanceDecision, error) {
	eval, err := evaluateMaintenanceWindow(instance.Spec.MaintenanceWindow, now)
	if err != nil {
		return maintenanceDecision{}, err
	}
	dec := maintenanceDecision{eval: eval}
	if !eval.enabled || eval.windowOpen || instance.Spec.Suspended {
		return dec, nil
	}

	existingSts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(instance), existingSts); err != nil {
		if apierrors.IsNotFound(err) {
			// Initial instance creation is never deferred.
			return dec, nil
		}
		return maintenanceDecision{}, fmt.Errorf("read existing StatefulSet for maintenance check: %w", err)
	}

	desiredSts := r.desiredStatefulSet(instance, secretHash, useManagedUsers, bootstrapPlan)
	pendingOps := detectDisruptiveOperations(existingSts, desiredSts, instance.Status.MaintenanceWindow, now)
	if len(pendingOps) == 0 {
		return dec, nil
	}

	if rec := evaluateMaintenanceOverride(ctx, r.Client, instance, secretHash, pendingOps, now); rec != nil {
		dec.appliedRecord = rec
		r.event(instance, corev1.EventTypeNormal, "MaintenanceWindowOverridden",
			fmt.Sprintf("Bypassed closed maintenance window (%s by %s): %s [%s]",
				rec.Class, rec.Actor, rec.Reason, formatDeferredSummary(pendingOps)))
		return dec, nil
	}

	dec.deferred = true
	dec.pendingOps = pendingOps
	if len(existingSts.Spec.Template.Spec.Containers) > 0 {
		dec.runningImage = existingSts.Spec.Template.Spec.Containers[0].Image
	}
	msg := fmt.Sprintf("Deferred disruptive operation(s) until maintenance window opens at %s: %s",
		formatNextWindowTime(eval.nextWindowStart), formatDeferredSummary(pendingOps))
	prevDeferred := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionMaintenanceDeferred)
	if prevDeferred == nil || prevDeferred.Status != metav1.ConditionTrue || prevDeferred.Message != msg {
		r.event(instance, corev1.EventTypeNormal, "MaintenanceOperationDeferred", msg)
	}
	return dec, nil
}

func formatNextWindowTime(t *metav1.Time) string {
	if t == nil {
		return "unknown"
	}
	return t.UTC().Format(time.RFC3339)
}

func (r *TerzoReconciler) blockPrerequisite(ctx context.Context, key types.NamespacedName, instance *databasev1alpha1.Terzo, msg string) (*ctrl.Result, error) {
	return r.blockPrerequisiteWithReason(ctx, key, instance, reasonPrerequisiteMissing, msg)
}

func (r *TerzoReconciler) blockPrerequisiteWithReason(ctx context.Context, key types.NamespacedName, instance *databasev1alpha1.Terzo, reason, msg string) (*ctrl.Result, error) {
	logf.FromContext(ctx).WithValues("terzo", key).Info("reconciliation blocked by invalid prerequisite", "reason", reason, "detail", msg)
	if !hasDegradedReasonAndMessage(instance.Status.Conditions, reason, msg) {
		r.event(instance, corev1.EventTypeWarning, reason, msg)
	}
	if err := r.setBlockedStatusWithReason(ctx, key, instance.Generation, reason, msg); err != nil {
		return nil, err
	}
	res := ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}
	return &res, nil
}

func (r *TerzoReconciler) checkPrerequisites(ctx context.Context, key types.NamespacedName, instance *databasev1alpha1.Terzo) (string, *ctrl.Result, error) {
	if wantReadReplicas(instance) > 0 && instance.Spec.ObjectStore == nil {
		res, err := r.blockPrerequisite(ctx, key, instance, "spec.readReplicas > 0 requires spec.objectStore to be configured")
		return "", res, err
	}
	if haErr := validateHASpec(instance); haErr != "" {
		res, err := r.blockPrerequisite(ctx, key, instance, haErr)
		return "", res, err
	}
	if studioErr := validateStudioSpec(instance); studioErr != "" {
		res, err := r.blockPrerequisite(ctx, key, instance, studioErr)
		return "", res, err
	}
	if streamErr := validateStreamingSpec(instance); streamErr != "" {
		res, err := r.blockPrerequisite(ctx, key, instance, streamErr)
		return "", res, err
	}
	if mwmErr := validateMaintenanceWindowSpec(instance.Spec.MaintenanceWindow); mwmErr != nil {
		res, err := r.blockPrerequisiteWithReason(ctx, key, instance, reasonInvalidMaintenanceWindow, mwmErr.Error())
		return "", res, err
	}
	if drErr := validateDisasterRecoverySpec(instance); drErr != nil {
		res, err := r.blockPrerequisiteWithReason(ctx, key, instance, reasonInvalidDRSpec, drErr.Error())
		return "", res, err
	}
	secretHash, err := r.validateReferencedSecrets(ctx, instance)
	if err != nil {
		res, statusErr := r.blockPrerequisite(ctx, key, instance, err.Error())
		return "", res, statusErr
	}
	return secretHash, nil, nil
}

func (r *TerzoReconciler) ensureManagedUsers(ctx context.Context, instance *databasev1alpha1.Terzo) (bool, error) {
	needManaged := instance.Spec.UsersSecretName != ""
	if !needManaged {
		existing := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: managedUsersSecretName(instance.Name)}, existing); err == nil {
			needManaged = true
		} else if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("check managed users secret: %w", err)
		}
	}
	if !needManaged {
		bindings := &databasev1alpha1.TerzoBindingList{}
		if err := r.List(ctx, bindings, client.InNamespace(instance.Namespace)); err != nil {
			return false, fmt.Errorf("list TerzoBindings: %w", err)
		}
		for i := range bindings.Items {
			if bindings.Items[i].Spec.InstanceName == instance.Name && bindings.Items[i].DeletionTimestamp.IsZero() {
				needManaged = true
				break
			}
		}
	}
	if !needManaged {
		return false, nil
	}
	if err := syncManagedUsersSecret(ctx, r.Client, r.Scheme, instance, nil); err != nil {
		return false, fmt.Errorf("sync managed users secret: %w", err)
	}
	return true, nil
}

func (r *TerzoReconciler) applyDesiredResources(ctx context.Context, instance *databasev1alpha1.Terzo, secretHash string, useManagedUsers bool, bootstrapPlan *resolvedBootstrapPlan) error {
	resources := []client.Object{
		r.desiredHeadlessService(instance),
		r.desiredClientService(instance),
		r.desiredStatefulSet(instance, secretHash, useManagedUsers, bootstrapPlan),
	}
	if isHAEnabled(instance) {
		resources = append(resources,
			haStandbyService(instance),
			desiredPodDisruptionBudget(instance),
		)
		if isWitnessEnabled(instance) {
			resources = append(resources, r.desiredWitnessStatefulSet(instance, secretHash))
		}
	} else if wantReadReplicas(instance) > 0 {
		resources = append(resources,
			r.desiredReadReplicaService(instance),
			r.desiredReadReplicaDeployment(instance, secretHash, useManagedUsers),
		)
	}
	if wantWorkers(instance) > 0 {
		resources = append(resources,
			r.desiredWorkersHeadlessService(instance),
			r.desiredWorkersDeployment(instance, secretHash, useManagedUsers),
		)
	}
	if isStudioEnabled(instance) {
		resources = append(resources,
			r.desiredStudioService(instance),
			r.desiredStudioDeployment(instance, secretHash),
		)
	}
	for _, object := range resources {
		if err := controllerutil.SetControllerReference(instance, object, r.Scheme); err != nil {
			return fmt.Errorf("set owner reference on %T: %w", object, err)
		}
		applyConfiguration, err := applyConfigurationFor(object)
		if err != nil {
			return err
		}
		if err := r.Apply(ctx, applyConfiguration, client.ForceOwnership, client.FieldOwner(fieldOwner)); err != nil {
			r.event(instance, corev1.EventTypeWarning, "ApplyFailed", err.Error())
			return fmt.Errorf("apply %T %s/%s: %w", object, object.GetNamespace(), object.GetName(), err)
		}
	}
	if !isStudioEnabled(instance) {
		if err := r.cleanupDisabledStudio(ctx, instance); err != nil {
			return err
		}
	}
	return nil
}

func (r *TerzoReconciler) observeReadReplicaCount(ctx context.Context, instance *databasev1alpha1.Terzo, haMode bool) (int32, error) {
	if haMode || wantReadReplicas(instance) == 0 {
		return 0, nil
	}
	dep := &appsv1.Deployment{}
	depKey := types.NamespacedName{Namespace: instance.Namespace, Name: readReplicaName(instance)}
	if err := r.Get(ctx, depKey, dep); err != nil {
		return 0, fmt.Errorf("read reconciled read-replica Deployment: %w", err)
	}
	return dep.Status.ReadyReplicas, nil
}

func (r *TerzoReconciler) observeWorkerCount(ctx context.Context, instance *databasev1alpha1.Terzo) (int32, error) {
	if wantWorkers(instance) == 0 {
		return 0, nil
	}
	dep := &appsv1.Deployment{}
	depKey := types.NamespacedName{Namespace: instance.Namespace, Name: workersDeploymentName(instance)}
	if err := r.Get(ctx, depKey, dep); err != nil {
		return 0, fmt.Errorf("read reconciled workers Deployment: %w", err)
	}
	return dep.Status.ReadyReplicas, nil
}

func (r *TerzoReconciler) reconcileSuspended(
	ctx context.Context,
	key types.NamespacedName,
	instance *databasev1alpha1.Terzo,
	statefulSet *appsv1.StatefulSet,
	readyReadReplicas, readyWorkers int32,
	maintDec maintenanceDecision,
	drEval drEvaluation,
	bootEval bootstrapEvaluation,
) (ctrl.Result, error) {
	suspended := isStatefulSetSuspended(statefulSet)
	if isWitnessEnabled(instance) {
		witnessSts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: witnessStatefulSetName(instance)}, witnessSts); err != nil {
			return ctrl.Result{}, fmt.Errorf("read reconciled witness StatefulSet: %w", err)
		}
		suspended = suspended && isStatefulSetSuspended(witnessSts)
	}
	wasSuspended := instance.Status.Phase == databasev1alpha1.TerzoPhaseSuspended
	if err := r.setSuspendedStatus(ctx, key, instance, statefulSet.Status.ReadyReplicas, readyReadReplicas, readyWorkers, suspended, maintDec, drEval, bootEval); err != nil {
		return ctrl.Result{}, err
	}
	if suspended {
		if !wasSuspended {
			r.event(instance, corev1.EventTypeNormal, reasonInstanceSuspended, "Terzo workload is suspended at zero replicas with PVC retained")
		}
		if drEval.requeueAfter > 0 {
			return ctrl.Result{RequeueAfter: drEval.requeueAfter}, nil
		}
		return ctrl.Result{}, nil
	}
	requeue := requeueWorkloadDelay
	if drEval.requeueAfter > 0 && drEval.requeueAfter < requeue {
		requeue = drEval.requeueAfter
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *TerzoReconciler) isWitnessReady(ctx context.Context, instance *databasev1alpha1.Terzo) (bool, error) {
	if !isWitnessEnabled(instance) {
		return true, nil
	}
	witnessSts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: witnessStatefulSetName(instance)}, witnessSts); err != nil {
		return false, fmt.Errorf("read reconciled witness StatefulSet: %w", err)
	}
	return isStatefulSetReady(witnessSts, instance.Spec.Image), nil
}

func (r *TerzoReconciler) isWorkloadReadyForImage(
	instance *databasev1alpha1.Terzo,
	statefulSet *appsv1.StatefulSet,
	targetImage string,
	witnessReady bool,
	obs haObservedState,
) bool {
	if isHAEnabled(instance) {
		return isHAStatefulSetReady(statefulSet, targetImage, haDataReplicas(instance)) &&
			witnessReady &&
			obs.primaryPod != "" &&
			!obs.upgradeActive
	}
	return isStatefulSetReady(statefulSet, targetImage)
}

func (r *TerzoReconciler) reconcileResult(
	instance *databasev1alpha1.Terzo,
	statefulSet *appsv1.StatefulSet,
	obs haObservedState,
	haMode, ready, wasReadyOnImage bool,
	maintDec maintenanceDecision,
	drEval drEvaluation,
	bootEval bootstrapEvaluation,
	now time.Time,
) ctrl.Result {
	var res ctrl.Result
	switch {
	case ready:
		if !wasReadyOnImage && !maintDec.deferred {
			msg := "Terzo workload reports one ready replica"
			if haMode {
				msg = fmt.Sprintf("Terzo HA cluster is ready with primary %s at epoch %d (%d/%d data pods ready)", obs.primaryPod, obs.epoch, statefulSet.Status.ReadyReplicas, haDataReplicas(instance))
			}
			r.event(instance, corev1.EventTypeNormal, "Ready", msg)
		}
		if haMode {
			res = ctrl.Result{RequeueAfter: requeueHAPollDelay}
		}
	case haMode && obs.upgradeActive:
		res = ctrl.Result{RequeueAfter: requeueHAUpgradeDelay}
	case haMode:
		res = ctrl.Result{RequeueAfter: requeueHAPollDelay}
	default:
		res = ctrl.Result{RequeueAfter: requeueWorkloadDelay}
	}
	if wakeup := maintenanceWakeupDelay(maintDec, now); wakeup > 0 {
		if res.RequeueAfter == 0 || wakeup < res.RequeueAfter {
			res.RequeueAfter = wakeup
		}
	}
	if drEval.requeueAfter > 0 {
		if res.RequeueAfter == 0 || drEval.requeueAfter < res.RequeueAfter {
			res.RequeueAfter = drEval.requeueAfter
		}
	}
	if bootEval.requeueAfter > 0 {
		if res.RequeueAfter == 0 || bootEval.requeueAfter < res.RequeueAfter {
			res.RequeueAfter = bootEval.requeueAfter
		}
	}
	return res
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

// isHAStatefulSetReady verifies HA StatefulSet convergence. Because HA mode uses
// UpdateStrategy: OnDelete, Kubernetes intentionally leaves CurrentRevision at
// the pre-upgrade revision and tracks rollout completion via UpdatedReplicas
// (combined with per-Pod revision checks in obs.upgradeActive).
func isHAStatefulSetReady(statefulSet *appsv1.StatefulSet, desiredImage string, desiredReplicas int32) bool {
	return statefulSet.Spec.Replicas != nil &&
		*statefulSet.Spec.Replicas == desiredReplicas &&
		len(statefulSet.Spec.Template.Spec.Containers) > 0 &&
		statefulSet.Spec.Template.Spec.Containers[0].Image == desiredImage &&
		statefulSet.Status.ObservedGeneration >= statefulSet.Generation &&
		statefulSet.Status.ReadyReplicas == desiredReplicas &&
		statefulSet.Status.UpdatedReplicas == desiredReplicas
}

func isStatefulSetSuspended(statefulSet *appsv1.StatefulSet) bool {
	return statefulSet.Spec.Replicas != nil &&
		*statefulSet.Spec.Replicas == 0 &&
		statefulSet.Status.ObservedGeneration >= statefulSet.Generation &&
		statefulSet.Status.Replicas == 0 &&
		statefulSet.Status.ReadyReplicas == 0
}

func (r *TerzoReconciler) validateReferencedSecrets(ctx context.Context, instance *databasev1alpha1.Terzo) (string, error) {
	type secretCheck struct {
		name              string
		keys              []string
		requireAnyNonZero bool
	}
	checks := []secretCheck{
		{name: instance.Spec.UsersSecretName, keys: []string{usersSecretKey}},
		{name: instance.Spec.TLSSecretName, keys: []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey}},
	}
	if instance.Spec.ObjectStore != nil && instance.Spec.ObjectStore.CredentialsSecretName != "" {
		checks = append(checks, secretCheck{name: instance.Spec.ObjectStore.CredentialsSecretName})
	}
	if isHAEnabled(instance) && instance.Spec.HighAvailability.TLSSecretName != "" {
		checks = append(checks, secretCheck{
			name: instance.Spec.HighAvailability.TLSSecretName,
			keys: []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey, haCACertKey},
		})
	}
	if studioSecret := studioLLMCredentialsSecretName(instance); studioSecret != "" {
		checks = append(checks, secretCheck{name: studioSecret, requireAnyNonZero: true})
	}
	if archSecret := archiveCredentialsSecretName(instance); archSecret != "" {
		checks = append(checks, secretCheck{name: archSecret})
	}
	if bootSecret := bootstrapCredentialsSecretName(instance); bootSecret != "" {
		checks = append(checks, secretCheck{name: bootSecret})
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
		if check.requireAnyNonZero {
			hasValue := false
			for _, val := range secret.Data {
				if len(val) > 0 {
					hasValue = true
					break
				}
			}
			if !hasValue {
				return "", fmt.Errorf("secret %s must contain at least one non-empty credential key", check.name)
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
	ports := servicePorts(instance)
	publishNotReady := false
	if isHAEnabled(instance) {
		publishNotReady = true
		ports = append(ports,
			corev1.ServicePort{Name: haPortName, Port: haPortOf(instance), Protocol: corev1.ProtocolTCP},
			corev1.ServicePort{Name: probePortName, Port: haProbePortOf(instance), Protocol: corev1.ProtocolTCP},
		)
	}
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kindService},
		ObjectMeta: metav1.ObjectMeta{Name: headlessServiceName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			ClusterIP:                corev1.ClusterIPNone,
			ClusterIPs:               []string{corev1.ClusterIPNone},
			PublishNotReadyAddresses: publishNotReady,
			Selector:                 labels,
			Ports:                    ports,
		},
	}
}

func (r *TerzoReconciler) desiredClientService(instance *databasev1alpha1.Terzo) *corev1.Service {
	selector := labelsFor(instance)
	if isHAEnabled(instance) {
		selector[componentLabelKey] = componentData
		selector[roleLabelKey] = rolePrimaryValue
	}
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kindService},
		ObjectMeta: metav1.ObjectMeta{Name: instance.Name, Namespace: instance.Namespace, Labels: labelsFor(instance)},
		Spec: corev1.ServiceSpec{
			Type:     serviceType(instance),
			Selector: selector,
			Ports:    servicePorts(instance),
		},
	}
}

func (r *TerzoReconciler) desiredStatefulSet(instance *databasev1alpha1.Terzo, secretHash string, useManagedUsers bool, bootstrapPlan *resolvedBootstrapPlan) *appsv1.StatefulSet {
	haMode := isHAEnabled(instance)
	labels := labelsFor(instance)
	if haMode {
		labels[componentLabelKey] = componentData
	}
	var podAnnotations map[string]string
	if secretHash != "" {
		podAnnotations = map[string]string{
			secretHashAnnotation: secretHash,
		}
	}
	replicas := haDataReplicas(instance)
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
	flightPort := flightPortOf(instance)

	var command []string
	var args []string
	var envVars []corev1.EnvVar
	var envFrom []corev1.EnvFromSource
	ports := []corev1.ContainerPort{
		{Name: flightPortName, ContainerPort: flightPort, Protocol: corev1.ProtocolTCP},
	}
	var readinessProbe, livenessProbe *corev1.Probe

	if haMode {
		command, args, envVars = haDataContainerSpec(instance, flightPort, useManagedUsers)
		if instance.Spec.ObjectStore != nil {
			objEnv, objEnvFrom := objectStoreEnv(instance.Spec.ObjectStore)
			envVars = append(envVars, objEnv...)
			envFrom = objEnvFrom
		}
		ports = append(ports,
			corev1.ContainerPort{Name: haPortName, ContainerPort: haPortOf(instance), Protocol: corev1.ProtocolTCP},
			corev1.ContainerPort{Name: probePortName, ContainerPort: haProbePortOf(instance), Protocol: corev1.ProtocolTCP},
		)
		readinessProbe = httpProbe("/readyz", haProbePortOf(instance), 3, 3)
		livenessProbe = httpProbe("/healthz", haProbePortOf(instance), 15, 10)
	} else {
		args = []string{
			flagDBDir, dataMountPath,
			flagFlight, flightAddressFor(instance, flightPort, useManagedUsers),
		}
		if instance.Spec.ObjectStore != nil {
			args = append(args,
				"--role", "primary",
				"--object-store", instance.Spec.ObjectStore.URL,
				"--cache-dir", "/tmp/terzo-cache",
			)
			envVars, envFrom = objectStoreEnv(instance.Spec.ObjectStore)
		}
		args = appendWorkerClientFlags(instance, args)
		args = appendArchiveFlags(instance, args)
		args = appendStreamingFlags(instance, args)
		readinessProbe = tcpProbe(flightPort, 5, 5)
		livenessProbe = tcpProbe(flightPort, 15, 10)
	}
	envVars, envFrom = appendArchiveEnv(instance, envVars, envFrom)

	container := corev1.Container{
		Name:            serviceBindingTypeValue,
		Image:           instance.Spec.Image,
		ImagePullPolicy: pullPolicy(instance),
		Command:         command,
		Args:            args,
		Env:             envVars,
		EnvFrom:         envFrom,
		Ports:           ports,
		Resources:       effectiveResources(instance),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapability}},
			ReadOnlyRootFilesystem:   &readOnlyRoot,
			RunAsNonRoot:             &runAsNonRoot,
			RunAsUser:                &nonRootUser,
			RunAsGroup:               &nonRootUser,
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: dataVolumeName, MountPath: dataMountPath},
			{Name: tmpVolumeName, MountPath: tmpMountPath},
		},
		ReadinessProbe: readinessProbe,
		LivenessProbe:  livenessProbe,
	}

	volumes := []corev1.Volume{{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	if useManagedUsers {
		if !haMode {
			container.Args = append(container.Args, "--users", "/etc/terzo/users/users.txt")
		}
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: usersVolumeName, MountPath: usersMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(usersVolumeName, managedUsersSecretName(instance.Name)))
	}
	if instance.Spec.TLSSecretName != "" {
		if !haMode {
			container.Args = append(container.Args,
				"--tls-cert", "/etc/terzo/tls/tls.crt",
				"--tls-key", "/etc/terzo/tls/tls.key",
			)
		}
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: tlsVolumeName, MountPath: tlsMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(tlsVolumeName, instance.Spec.TLSSecretName))
	}
	if haMode && instance.Spec.HighAvailability.TLSSecretName != "" {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: haTLSVolumeName, MountPath: haTLSMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(haTLSVolumeName, instance.Spec.HighAvailability.TLSSecretName))
	}

	sts := &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsV1APIVersion, Kind: "StatefulSet"},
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
	if haMode {
		sts.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
			Type: appsv1.OnDeleteStatefulSetStrategyType,
		}
		sts.Spec.Template.Spec.Affinity = haAffinityFor(instance)
	}
	appendBootstrapInitContainer(instance, bootstrapPlan, sts)
	return sts
}

func (r *TerzoReconciler) desiredReadReplicaService(instance *databasev1alpha1.Terzo) *corev1.Service {
	labels := readReplicaLabelsFor(instance)
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kindService},
		ObjectMeta: metav1.ObjectMeta{Name: readReplicaName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Type:     serviceType(instance),
			Selector: labels,
			Ports:    servicePorts(instance),
		},
	}
}

func (r *TerzoReconciler) desiredReadReplicaDeployment(instance *databasev1alpha1.Terzo, secretHash string, useManagedUsers bool) *appsv1.Deployment {
	labels := readReplicaLabelsFor(instance)
	var podAnnotations map[string]string
	if secretHash != "" {
		podAnnotations = map[string]string{
			secretHashAnnotation: secretHash,
		}
	}
	replicas := wantReadReplicas(instance)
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
	flightPort := flightPortOf(instance)

	args := []string{
		flagDBDir, dataMountPath,
		"--role", "replica",
		"--object-store", instance.Spec.ObjectStore.URL,
		"--cache-dir", "/tmp/terzo-cache",
		flagFlight, flightAddressFor(instance, flightPort, useManagedUsers),
	}
	if instance.Spec.ObjectStore.ReplicaSyncMs != nil {
		args = append(args, "--sync-ms", fmt.Sprintf("%d", *instance.Spec.ObjectStore.ReplicaSyncMs))
	}
	envVars, envFrom := objectStoreEnv(instance.Spec.ObjectStore)

	container := corev1.Container{
		Name:            "terzo-replica",
		Image:           instance.Spec.Image,
		ImagePullPolicy: pullPolicy(instance),
		Args:            args,
		Env:             envVars,
		EnvFrom:         envFrom,
		Ports: []corev1.ContainerPort{
			{Name: flightPortName, ContainerPort: flightPort, Protocol: corev1.ProtocolTCP},
		},
		Resources: effectiveResources(instance),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapability}},
			ReadOnlyRootFilesystem:   &readOnlyRoot,
			RunAsNonRoot:             &runAsNonRoot,
			RunAsUser:                &nonRootUser,
			RunAsGroup:               &nonRootUser,
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: dataVolumeName, MountPath: dataMountPath},
			{Name: tmpVolumeName, MountPath: tmpMountPath},
		},
		ReadinessProbe: tcpProbe(flightPort, 5, 5),
		LivenessProbe:  tcpProbe(flightPort, 15, 10),
	}

	volumes := []corev1.Volume{
		{Name: dataVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	if useManagedUsers {
		container.Args = append(container.Args, "--users", "/etc/terzo/users/users.txt")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: usersVolumeName, MountPath: usersMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(usersVolumeName, managedUsersSecretName(instance.Name)))
	}
	if instance.Spec.TLSSecretName != "" {
		container.Args = append(container.Args,
			"--tls-cert", "/etc/terzo/tls/tls.crt",
			"--tls-key", "/etc/terzo/tls/tls.key",
		)
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: tlsVolumeName, MountPath: tlsMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(tlsVolumeName, instance.Spec.TLSSecretName))
	}

	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsV1APIVersion, Kind: kindDeployment},
		ObjectMeta: metav1.ObjectMeta{Name: readReplicaName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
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
		},
	}
}

func (r *TerzoReconciler) setBlockedStatusWithReason(ctx context.Context, key types.NamespacedName, generation int64, reason, message string) error {
	return r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoPhaseDegraded
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: reason, Message: message, ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: "Blocked", Message: message, ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
			Reason: reason, Message: message, ObservedGeneration: generation,
		})
	})
}

func (r *TerzoReconciler) setSuspendedStatus(ctx context.Context, key types.NamespacedName, instance *databasev1alpha1.Terzo, readyReplicas, readyReadReplicas, readyWorkers int32, suspended bool, maintDec maintenanceDecision, drEval drEvaluation, bootEval bootstrapEvaluation) error {
	return r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
		flightPort := flightPortOf(instance)
		threshold := effectiveStuckCleanupSeconds(instance.Spec.StuckCleanupWarningSeconds)
		status.ObservedGeneration = instance.Generation
		status.ServiceName = instance.Name
		status.FlightEndpoint = fmt.Sprintf("%s://%s.%s.svc:%d", flightScheme(instance), instance.Name, instance.Namespace, flightPort)
		status.ReadyReadReplicas = readyReadReplicas
		status.ReadyWorkers = readyWorkers
		status.ReadEndpoint = readReplicaEndpoint(instance, flightPort)
		status.StudioEndpoint = studioEndpoint(instance)
		status.StudioReady = false
		status.MaintenanceWindow = buildMaintenanceWindowStatus(status.MaintenanceWindow, maintDec)
		status.DeletionProtection = isDeletionProtectionEnabled(instance)
		status.EffectiveRetentionPolicy = retentionPolicy(instance)
		status.EffectiveStuckCleanupWarningSeconds = threshold
		status.DisasterRecovery = drEval.status
		status.Bootstrap = bootEval.status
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
		setMaintenanceConditions(&status.Conditions, maintDec, instance.Generation)
		setDRConditions(&status.Conditions, drEval, instance.Generation)
		setBootstrapCondition(&status.Conditions, bootEval, instance.Generation)
		setCleanupStuckCondition(&status.Conditions, false, 0, threshold, instance.Generation)
	})
}

func (r *TerzoReconciler) setConvergedStatus(ctx context.Context, key types.NamespacedName, instance *databasev1alpha1.Terzo, readyReplicas, readyReadReplicas, readyWorkers int32, studioReady, ready bool, obs haObservedState, maintDec maintenanceDecision, drEval drEvaluation, bootEval bootstrapEvaluation, targetImage string) error {
	return r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
		flightPort := flightPortOf(instance)
		threshold := effectiveStuckCleanupSeconds(instance.Spec.StuckCleanupWarningSeconds)
		status.ObservedGeneration = instance.Generation
		status.ReadyReplicas = readyReplicas
		status.ReadyReadReplicas = readyReadReplicas
		status.ReadyWorkers = readyWorkers
		status.ServiceName = instance.Name
		status.FlightEndpoint = fmt.Sprintf("%s://%s.%s.svc:%d", flightScheme(instance), instance.Name, instance.Namespace, flightPort)
		status.ReadEndpoint = readReplicaEndpoint(instance, flightPort)
		status.StudioEndpoint = studioEndpoint(instance)
		status.StudioReady = studioReady
		status.Archive = effectiveArchiveStatus(instance, obs)
		status.MaintenanceWindow = buildMaintenanceWindowStatus(status.MaintenanceWindow, maintDec)
		status.DeletionProtection = isDeletionProtectionEnabled(instance)
		status.EffectiveRetentionPolicy = retentionPolicy(instance)
		status.EffectiveStuckCleanupWarningSeconds = threshold
		status.DisasterRecovery = drEval.status
		status.Bootstrap = bootEval.status
		if isHAEnabled(instance) {
			status.PrimaryPod = obs.primaryPod
			status.Epoch = obs.epoch
			status.StandbyPods = obs.standbyPods
			status.SyncDegraded = obs.syncDegraded
		} else {
			status.PrimaryPod = ""
			status.Epoch = 0
			status.StandbyPods = nil
			status.SyncDegraded = false
		}
		if ready || status.EffectiveImage == "" {
			status.EffectiveImage = targetImage
		}

		if ready {
			status.Phase = databasev1alpha1.TerzoPhaseReady
			readyMsg := "The StatefulSet reports one ready replica"
			if isHAEnabled(instance) {
				readyMsg = fmt.Sprintf("HA cluster ready: primary=%s epoch=%d standbys=%d", obs.primaryPod, obs.epoch, len(obs.standbyPods))
			}
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionTrue, Reason: "WorkloadReady", Message: readyMsg, ObservedGeneration: instance.Generation})
			if maintDec.deferred {
				deferMsg := fmt.Sprintf("Deferred %s until maintenance window opens at %s", formatDeferredSummary(maintDec.pendingOps), formatNextWindowTime(maintDec.eval.nextWindowStart))
				apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: reasonDeferredToMaintenanceWindow, Message: deferMsg, ObservedGeneration: instance.Generation})
			} else {
				apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: "Reconciled", Message: "The desired workload is reconciled", ObservedGeneration: instance.Generation})
			}
		} else {
			status.Phase = databasev1alpha1.TerzoPhaseProgressing
			waitMsg := "Waiting for the StatefulSet replica to become ready"
			if isHAEnabled(instance) {
				if obs.upgradeActive {
					waitMsg = fmt.Sprintf("Executing zero-downtime HA rolling upgrade (primary=%s, epoch=%d)", obs.primaryPod, obs.epoch)
				} else {
					waitMsg = fmt.Sprintf("Waiting for HA quorum and primary election (%d/%d data pods ready)", readyReplicas, haDataReplicas(instance))
				}
			}
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse, Reason: "WorkloadNotReady", Message: waitMsg, ObservedGeneration: instance.Generation})
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: "Reconciling", Message: "The workload has been applied and is converging", ObservedGeneration: instance.Generation})
		}
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse, Reason: reasonAsExpected, Message: "No blocking prerequisite or apply failure is known", ObservedGeneration: instance.Generation})
		setMaintenanceConditions(&status.Conditions, maintDec, instance.Generation)
		setDRConditions(&status.Conditions, drEval, instance.Generation)
		setBootstrapCondition(&status.Conditions, bootEval, instance.Generation)
		setCleanupStuckCondition(&status.Conditions, false, 0, threshold, instance.Generation)
	})
}

func setMaintenanceConditions(conditions *[]metav1.Condition, dec maintenanceDecision, generation int64) {
	switch {
	case !dec.eval.enabled:
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:               databasev1alpha1.ConditionMaintenanceWindowOpen,
			Status:             metav1.ConditionTrue,
			Reason:             reasonMaintenanceWindowUnrestricted,
			Message:            "No maintenance window restriction is enabled (development default)",
			ObservedGeneration: generation,
		})
	case dec.eval.windowOpen:
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:               databasev1alpha1.ConditionMaintenanceWindowOpen,
			Status:             metav1.ConditionTrue,
			Reason:             reasonMaintenanceWindowOpen,
			Message:            fmt.Sprintf("Maintenance window is open until %s (%s)", formatNextWindowTime(dec.eval.currentWindowEnd), dec.eval.effectiveTimeZone),
			ObservedGeneration: generation,
		})
	default:
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:               databasev1alpha1.ConditionMaintenanceWindowOpen,
			Status:             metav1.ConditionFalse,
			Reason:             reasonMaintenanceWindowClosed,
			Message:            fmt.Sprintf("Maintenance window is closed; next opens at %s (%s)", formatNextWindowTime(dec.eval.nextWindowStart), dec.eval.effectiveTimeZone),
			ObservedGeneration: generation,
		})
	}

	if dec.deferred {
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:               databasev1alpha1.ConditionMaintenanceDeferred,
			Status:             metav1.ConditionTrue,
			Reason:             reasonDeferredToMaintenanceWindow,
			Message:            fmt.Sprintf("Deferred disruptive operation(s) until maintenance window opens at %s: %s", formatNextWindowTime(dec.eval.nextWindowStart), formatDeferredSummary(dec.pendingOps)),
			ObservedGeneration: generation,
		})
	} else {
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:               databasev1alpha1.ConditionMaintenanceDeferred,
			Status:             metav1.ConditionFalse,
			Reason:             reasonNoDeferredOperations,
			Message:            "No disruptive operations are currently deferred",
			ObservedGeneration: generation,
		})
	}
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
	case *appsv1.Deployment:
		configuration = &applyappsv1.DeploymentApplyConfiguration{}
	case *corev1.Service:
		configuration = &applycorev1.ServiceApplyConfiguration{}
	case *policyv1.PodDisruptionBudget:
		configuration = &applypolicyv1.PodDisruptionBudgetApplyConfiguration{}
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
		objSecret := ""
		if instance.Spec.ObjectStore != nil {
			objSecret = instance.Spec.ObjectStore.CredentialsSecretName
		}
		haTLSSecret := ""
		if instance.Spec.HighAvailability != nil {
			haTLSSecret = instance.Spec.HighAvailability.TLSSecretName
		}
		studioSecret := studioLLMCredentialsSecretName(instance)
		archSecret := archiveCredentialsSecretName(instance)
		bootSecret := bootstrapCredentialsSecretName(instance)
		if instance.Spec.UsersSecretName == secret.Name || instance.Spec.TLSSecretName == secret.Name || objSecret == secret.Name || haTLSSecret == secret.Name || studioSecret == secret.Name || archSecret == secret.Name || bootSecret == secret.Name || slices.Contains(drEmergencySecretNames(instance), secret.Name) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(instance)})
		}
	}
	return requests
}

func (r *TerzoReconciler) requestsForPod(_ context.Context, object client.Object) []reconcile.Request {
	pod, ok := object.(*corev1.Pod)
	if !ok {
		return nil
	}
	instanceName := pod.Labels[labelTerzoInstance]
	if instanceName == "" || pod.Labels[componentLabelKey] != componentData {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: pod.Namespace, Name: instanceName}}}
}

func (r *TerzoReconciler) requestsForBinding(_ context.Context, object client.Object) []reconcile.Request {
	binding, ok := object.(*databasev1alpha1.TerzoBinding)
	if !ok || binding.Spec.InstanceName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: binding.Namespace, Name: binding.Spec.InstanceName}}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *TerzoReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&databasev1alpha1.Terzo{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&appsv1.Deployment{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.Service{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.requestsForPod)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requestsForSecret)).
		Watches(&databasev1alpha1.TerzoBinding{}, handler.EnqueueRequestsFromMapFunc(r.requestsForBinding)).
		Named("terzo").
		Complete(r)
}

func labelsFor(instance *databasev1alpha1.Terzo) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "terzo",
		"app.kubernetes.io/instance":   instance.Name,
		"app.kubernetes.io/managed-by": "terzo-operator",
		labelTerzoInstance:             instance.Name,
	}
}

func readReplicaLabelsFor(instance *databasev1alpha1.Terzo) map[string]string {
	labels := labelsFor(instance)
	labels["database.terzo.io/role"] = "replica"
	return labels
}

func headlessServiceName(instance *databasev1alpha1.Terzo) string { return instance.Name + "-headless" }
func readReplicaName(instance *databasev1alpha1.Terzo) string     { return instance.Name + "-ro" }

func wantReadReplicas(instance *databasev1alpha1.Terzo) int32 {
	if instance.Spec.ReadReplicas == nil || *instance.Spec.ReadReplicas <= 0 {
		return 0
	}
	return *instance.Spec.ReadReplicas
}

func readReplicaEndpoint(instance *databasev1alpha1.Terzo, flightPort int32) string {
	if !isHAEnabled(instance) && wantReadReplicas(instance) == 0 {
		return ""
	}
	return fmt.Sprintf("%s://%s.%s.svc:%d", flightScheme(instance), readReplicaName(instance), instance.Namespace, flightPort)
}

func objectStoreEnv(cfg *databasev1alpha1.TerzoObjectStoreSpec) ([]corev1.EnvVar, []corev1.EnvFromSource) {
	var envVars []corev1.EnvVar
	if cfg.Endpoint != "" {
		envVars = append(envVars, corev1.EnvVar{Name: "TERZO_S3_ENDPOINT", Value: cfg.Endpoint})
	}
	if cfg.Region != "" {
		envVars = append(envVars, corev1.EnvVar{Name: "TERZO_S3_REGION", Value: cfg.Region})
	}
	if cfg.AllowHTTP {
		envVars = append(envVars, corev1.EnvVar{Name: "TERZO_S3_ALLOW_HTTP", Value: "true"})
	}
	var envFrom []corev1.EnvFromSource
	if cfg.CredentialsSecretName != "" {
		envFrom = append(envFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: cfg.CredentialsSecretName}},
		})
	}
	return envVars, envFrom
}

func flightPortOf(instance *databasev1alpha1.Terzo) int32 {
	flightPort := instance.Spec.FlightPort
	if flightPort == 0 {
		flightPort = defaultFlightPort
	}
	return flightPort
}

func servicePorts(instance *databasev1alpha1.Terzo) []corev1.ServicePort {
	flightPort := flightPortOf(instance)
	return []corev1.ServicePort{
		{Name: flightPortName, Port: flightPort, Protocol: corev1.ProtocolTCP},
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

func clampIntToInt32(n int) int32 {
	if n <= 0 {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

func intstrFromInt32(value int32) intstr.IntOrString { return intstr.FromInt32(value) }

func flightAddressFor(instance *databasev1alpha1.Terzo, flightPort int32, useManagedUsers bool) string {
	if (useManagedUsers || instance.Spec.UsersSecretName != "") && instance.Spec.TLSSecretName != "" {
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
