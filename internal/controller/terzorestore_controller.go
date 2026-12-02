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

	batchv1 "k8s.io/api/batch/v1"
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
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

// TerzoRestoreReconciler reconciles a TerzoRestore object.
type TerzoRestoreReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups=database.terzo.io,resources=terzorestores,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzorestores/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzorestores/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch

// Reconcile drives one TerzoRestore toward completion via an owned restricted batch/v1 Job.
//
// Pre-conditions: the TerzoRestore CR has passed structural API validation, the
// target Terzo instance exists in the same namespace, and when creating a new
// restore Job the referenced TerzoBackup exists, is not terminating, and is in
// phase Succeeded with a non-empty status.artifactPath.
// Post-conditions: an owned restricted batch/v1 restore Job extracts
// status.artifactPath from /backup onto data-<instanceName>-0 at
// /var/lib/terzo and status records Succeeded, Running, or Failed.
// Invariants: immutable spec fields (instanceName, backupName) are never
// mutated, missing, terminating, or unfinished backups fail fast without
// spawning a new Job while already-running restore Jobs converge to completion,
// and status updates use retry.RetryOnConflict.
// Reconcile-trigger conditions: TerzoRestore CR create/update/delete or owned
// batch/v1 Job status changes.
func (r *TerzoRestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("terzorestore", req.NamespacedName)
	restore := &databasev1alpha1.TerzoRestore{}
	if err := r.Get(ctx, req.NamespacedName, restore); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	jobKey := types.NamespacedName{Namespace: restore.Namespace, Name: restoreJobName(restore.Name)}
	job := &batchv1.Job{}
	jobErr := r.Get(ctx, jobKey, job)
	if jobErr != nil && !apierrors.IsNotFound(jobErr) {
		return ctrl.Result{}, fmt.Errorf("get restore Job %s: %w", jobKey, jobErr)
	}
	if apierrors.IsNotFound(jobErr) {
		var createJob *batchv1.Job
		if restore.Spec.PointInTime != nil {
			instance, plan, failReason, err := validatePITRRestorePrerequisites(ctx, r.Client, restore)
			if err != nil {
				log.Info("PITR restore blocked by prerequisite", "reason", failReason, "detail", err.Error())
				if !hasDegradedReasonAndMessage(restore.Status.Conditions, failReason, err.Error()) {
					r.event(restore, corev1.EventTypeWarning, failReason, err.Error())
				}
				if statusErr := r.setRestoreFailedStatus(ctx, req.NamespacedName, restore.Generation, failReason, err.Error()); statusErr != nil {
					return ctrl.Result{}, statusErr
				}
				return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
			}
			createJob = desiredPITRRestoreJob(restore, instance, plan)
		} else {
			instance, backup, err := r.validateRestorePrerequisites(ctx, restore)
			if err != nil {
				log.Info("restore blocked by missing prerequisite", "reason", err.Error())
				if !hasDegradedReasonAndMessage(restore.Status.Conditions, reasonPrerequisiteMissing, err.Error()) {
					r.event(restore, corev1.EventTypeWarning, reasonPrerequisiteMissing, err.Error())
				}
				if statusErr := r.setRestoreFailedStatus(ctx, req.NamespacedName, restore.Generation, reasonPrerequisiteMissing, err.Error()); statusErr != nil {
					return ctrl.Result{}, statusErr
				}
				return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
			}
			createJob = r.desiredRestoreJob(restore, instance, backup)
		}
		job = createJob
		if err := controllerutil.SetControllerReference(restore, job, r.Scheme); err != nil {
			return ctrl.Result{}, fmt.Errorf("set owner reference on restore Job: %w", err)
		}
		if err := r.Create(ctx, job); err != nil {
			r.event(restore, corev1.EventTypeWarning, "JobCreateFailed", err.Error())
			return ctrl.Result{}, fmt.Errorf("create restore Job %s: %w", jobKey, err)
		}
	}

	if job.Status.Succeeded > 0 {
		restoredFrom, targetDB, recoveryPoint := r.resolveRestoreOutcome(ctx, restore)
		wasSucceeded := restore.Status.Phase == databasev1alpha1.TerzoRestorePhaseSucceeded
		if err := r.setRestoreSucceededStatus(ctx, req.NamespacedName, restore.Generation, restoredFrom, targetDB, recoveryPoint); err != nil {
			return ctrl.Result{}, err
		}
		if !wasSucceeded {
			r.event(restore, corev1.EventTypeNormal, "RestoreSucceeded", fmt.Sprintf("Restored Terzo data from %s", restoredFrom))
		}
		return ctrl.Result{}, nil
	}
	if job.Status.Failed > 0 {
		msg := fmt.Sprintf("restore Job %s failed", job.Name)
		wasFailed := restore.Status.Phase == databasev1alpha1.TerzoRestorePhaseFailed &&
			hasDegradedReasonAndMessage(restore.Status.Conditions, reasonJobFailed, msg)
		if err := r.setRestoreFailedStatus(ctx, req.NamespacedName, restore.Generation, reasonJobFailed, msg); err != nil {
			return ctrl.Result{}, err
		}
		if !wasFailed {
			r.event(restore, corev1.EventTypeWarning, "RestoreFailed", msg)
		}
		return ctrl.Result{}, nil
	}

	if err := r.setRestoreRunningStatus(ctx, req.NamespacedName, restore.Generation); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueProgressDelay}, nil
}

func (r *TerzoRestoreReconciler) resolveRestoreOutcome(ctx context.Context, restore *databasev1alpha1.TerzoRestore) (string, string, string) {
	if restore.Spec.PointInTime != nil {
		rp, _, _ := parsePITRTarget(restore.Spec.PointInTime)
		dbUpper := restore.Spec.PointInTime.DatabaseName
		instance := &databasev1alpha1.Terzo{}
		_ = r.Get(ctx, types.NamespacedName{Namespace: restore.Namespace, Name: restore.Spec.InstanceName}, instance)
		if store, err := resolvePITRArchiveStore(ctx, r.Client, restore, instance); err == nil {
			return fmt.Sprintf("%s/%s@%s", store.URL, dbUpper, rp), dbUpper, rp
		}
		return rp, dbUpper, rp
	}
	return r.resolveRestoredFrom(ctx, restore), "", ""
}

func (r *TerzoRestoreReconciler) resolveRestoredFrom(ctx context.Context, restore *databasev1alpha1.TerzoRestore) string {
	if restore.Status.RestoredFrom != "" {
		return restore.Status.RestoredFrom
	}
	backup := &databasev1alpha1.TerzoBackup{}
	backupKey := types.NamespacedName{Namespace: restore.Namespace, Name: restore.Spec.BackupName}
	if err := r.Get(ctx, backupKey, backup); err == nil && backup.Status.ArtifactPath != "" {
		return backup.Status.ArtifactPath
	}
	return backupArtifactPath(restore.Spec.BackupName)
}

func (r *TerzoRestoreReconciler) validateRestorePrerequisites(
	ctx context.Context,
	restore *databasev1alpha1.TerzoRestore,
) (*databasev1alpha1.Terzo, *databasev1alpha1.TerzoBackup, error) {
	instance := &databasev1alpha1.Terzo{}
	instanceKey := types.NamespacedName{Namespace: restore.Namespace, Name: restore.Spec.InstanceName}
	if err := r.Get(ctx, instanceKey, instance); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, fmt.Errorf("target Terzo instance %s is missing", restore.Spec.InstanceName)
		}
		return nil, nil, fmt.Errorf("read Terzo instance %s: %w", restore.Spec.InstanceName, err)
	}

	backup := &databasev1alpha1.TerzoBackup{}
	backupKey := types.NamespacedName{Namespace: restore.Namespace, Name: restore.Spec.BackupName}
	if err := r.Get(ctx, backupKey, backup); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, fmt.Errorf("source TerzoBackup %s is missing", restore.Spec.BackupName)
		}
		return nil, nil, fmt.Errorf("read TerzoBackup %s: %w", restore.Spec.BackupName, err)
	}
	if !backup.DeletionTimestamp.IsZero() {
		return nil, nil, fmt.Errorf("source TerzoBackup %s is terminating", restore.Spec.BackupName)
	}
	if backup.Status.Phase != databasev1alpha1.TerzoBackupPhaseSucceeded || backup.Status.ArtifactPath == "" {
		return nil, nil, fmt.Errorf("source TerzoBackup %s has not succeeded yet", restore.Spec.BackupName)
	}
	return instance, backup, nil
}

func (r *TerzoRestoreReconciler) desiredRestoreJob(
	restore *databasev1alpha1.TerzoRestore,
	instance *databasev1alpha1.Terzo,
	backup *databasev1alpha1.TerzoBackup,
) *batchv1.Job {
	labels := labelsForRestore(restore)
	return buildRestrictedDataJob(
		restoreJobName(restore.Name),
		restore.Namespace,
		labels,
		instance,
		"restore",
		shellCommand(fmt.Sprintf("tar --no-overwrite-dir --no-same-owner --no-same-permissions -m -xzf %s -C %s", backup.Status.ArtifactPath, dataMountPath)),
		restore.Spec.InstanceName,
		false,
		backup.Spec.StorageClaimName,
		true,
	)
}

func (r *TerzoRestoreReconciler) setRestoreRunningStatus(ctx context.Context, key types.NamespacedName, generation int64) error {
	return r.updateRestoreStatus(ctx, key, func(status *databasev1alpha1.TerzoRestoreStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoRestorePhaseRunning
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: "JobRunning", Message: "Restore Job is in progress", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue,
			Reason: "Running", Message: "Restore Job has been created and is running", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "No blocking prerequisite or Job failure detected", ObservedGeneration: generation,
		})
	})
}

func (r *TerzoRestoreReconciler) setRestoreSucceededStatus(ctx context.Context, key types.NamespacedName, generation int64, restoredFrom, targetDB, recoveryPoint string) error {
	return r.updateRestoreStatus(ctx, key, func(status *databasev1alpha1.TerzoRestoreStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoRestorePhaseSucceeded
		status.RestoredFrom = restoredFrom
		status.TargetDatabase = targetDB
		status.RecoveryPoint = recoveryPoint
		if status.CompletedAt == nil {
			now := metav1.Now()
			status.CompletedAt = &now
		}
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionTrue,
			Reason: "RestoreSucceeded", Message: "Restore Job completed and recovered Terzo data onto instance PVC", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: "Completed", Message: "Restore Job finished", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "Restore completed without errors", ObservedGeneration: generation,
		})
	})
}

func (r *TerzoRestoreReconciler) setRestoreFailedStatus(ctx context.Context, key types.NamespacedName, generation int64, reason, message string) error {
	return r.updateRestoreStatus(ctx, key, func(status *databasev1alpha1.TerzoRestoreStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoRestorePhaseFailed
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: reason, Message: message, ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: reason, Message: message, ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
			Reason: reason, Message: message, ObservedGeneration: generation,
		})
	})
}

func (r *TerzoRestoreReconciler) updateRestoreStatus(ctx context.Context, key types.NamespacedName, mutate func(*databasev1alpha1.TerzoRestoreStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &databasev1alpha1.TerzoRestore{}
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

func (r *TerzoRestoreReconciler) event(restore *databasev1alpha1.TerzoRestore, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(restore, nil, eventType, reason, reason, "%s", message)
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *TerzoRestoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&databasev1alpha1.TerzoRestore{}).
		Owns(&batchv1.Job{}).
		Named("terzorestore").
		Complete(r)
}

func restoreJobName(restoreName string) string {
	return fmt.Sprintf("terzorestore-%s", restoreName)
}

func labelsForRestore(restore *databasev1alpha1.TerzoRestore) map[string]string {
	return map[string]string{
		labelAppName:                "terzo-restore",
		labelAppInstance:            restore.Name,
		labelAppManagedBy:           fieldOwner,
		labelTerzoInstance:          restore.Spec.InstanceName,
		"database.terzo.io/restore": restore.Name,
	}
}
