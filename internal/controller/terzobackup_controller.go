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
	"strings"
	"time"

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
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	backupVolumeName           = "backup"
	dataMountPath              = "/var/lib/terzo"
	backupMountPath            = "/backup"
	backupCleanupFinalizer     = "database.terzo.io/backup-cleanup"
	reasonPrerequisiteMissing  = "PrerequisiteMissing"
	reasonAsExpected           = "AsExpected"
	reasonJobFailed            = "JobFailed"
	reasonBackupInUseByRestore = "BackupInUseByRestore"
	defaultCleanupImage        = "ghcr.io/fischerjulian/terzo:latest"
	labelAppName               = "app.kubernetes.io/name"
	labelAppInstance           = "app.kubernetes.io/instance"
	labelAppManagedBy          = "app.kubernetes.io/managed-by"
	labelTerzoInstance         = "database.terzo.io/instance"
)

// TerzoBackupReconciler reconciles a TerzoBackup object.
type TerzoBackupReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// Now returns the current wall-clock time; injectable for deterministic stuck-cleanup tests.
	Now func() time.Time
}

func (r *TerzoBackupReconciler) currentTime() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackups/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackups/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch

// Reconcile drives one TerzoBackup toward completion via an owned restricted batch/v1 Job
// and coordinates safe archive cleanup on deletion when DeletionPolicy=Delete.
//
// Pre-conditions: the TerzoBackup CR has passed structural API validation and
// references an existing Terzo instance in the same namespace; when deleting a
// finalizer-guarded backup (under both Retain and Delete policies), no
// TerzoRestore referencing the backup is in a non-terminal phase (Pending or
// Running).
// Post-conditions: an owned restricted batch/v1 backup Job archives
// /var/lib/terzo to /backup/<name>.tar.gz and status records Succeeded,
// Running, or Failed; on deletion, active restores are guarded before releasing
// the finalizer immediately (Retain) or after an owned cleanup Job mounting only
// the backup PVC removes /backup/<name>.tar.gz (Delete).
// Invariants: immutable spec fields (instanceName, storageClaimName) are never
// mutated, active restores block backup deletion under both Retain and Delete
// policies with Reason=BackupInUseByRestore, cleanup Jobs never mount the
// instance data PVC, and status updates use retry.RetryOnConflict.
// Reconcile-trigger conditions: TerzoBackup CR create/update/delete, owned
// batch/v1 Job status changes, or TerzoRestore status transitions.
func (r *TerzoBackupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("terzobackup", req.NamespacedName)
	backup := &databasev1alpha1.TerzoBackup{}
	if err := r.Get(ctx, req.NamespacedName, backup); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !backup.DeletionTimestamp.IsZero() {
		return r.reconcileBackupDeletion(ctx, req.NamespacedName, backup)
	}

	if err := r.ensureBackupFinalizer(ctx, backup); err != nil {
		return ctrl.Result{}, err
	}

	instance := &databasev1alpha1.Terzo{}
	instanceKey := types.NamespacedName{Namespace: backup.Namespace, Name: backup.Spec.InstanceName}
	if err := r.Get(ctx, instanceKey, instance); err != nil {
		msg := fmt.Sprintf("target Terzo instance %s is missing", backup.Spec.InstanceName)
		if !apierrors.IsNotFound(err) {
			msg = fmt.Sprintf("read Terzo instance %s: %v", backup.Spec.InstanceName, err)
		}
		log.Info("backup blocked by missing prerequisite", "reason", msg)
		if !hasDegradedReasonAndMessage(backup.Status.Conditions, reasonPrerequisiteMissing, msg) {
			r.event(backup, corev1.EventTypeWarning, reasonPrerequisiteMissing, msg)
		}
		if statusErr := r.setBackupFailedStatus(ctx, req.NamespacedName, backup.Generation, reasonPrerequisiteMissing, msg); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
	}

	if isDRBackup(backup) {
		if err := validateDRBackupPrerequisites(ctx, r.Client, backup); err != nil {
			msg := err.Error()
			log.Info("DR backup blocked by missing prerequisite", "reason", msg)
			if !hasDegradedReasonAndMessage(backup.Status.Conditions, reasonPrerequisiteMissing, msg) {
				r.event(backup, corev1.EventTypeWarning, reasonPrerequisiteMissing, msg)
			}
			if statusErr := r.setBackupFailedStatus(ctx, req.NamespacedName, backup.Generation, reasonPrerequisiteMissing, msg); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
		}
	}

	jobKey := types.NamespacedName{Namespace: backup.Namespace, Name: backupJobName(backup.Name)}
	job := &batchv1.Job{}
	if err := r.Get(ctx, jobKey, job); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get backup Job %s: %w", jobKey, err)
		}
		if isDRBackup(backup) {
			job = desiredDRBackupJob(backup, instance)
		} else {
			job = r.desiredBackupJob(backup, instance)
		}
		if err := controllerutil.SetControllerReference(backup, job, r.Scheme); err != nil {
			return ctrl.Result{}, fmt.Errorf("set owner reference on backup Job: %w", err)
		}
		if err := r.Create(ctx, job); err != nil {
			r.event(backup, corev1.EventTypeWarning, "JobCreateFailed", err.Error())
			return ctrl.Result{}, fmt.Errorf("create backup Job %s: %w", jobKey, err)
		}
	}

	artifactPath := resolveBackupArtifactPath(backup)
	if job.Status.Succeeded > 0 {
		wasSucceeded := backup.Status.Phase == databasev1alpha1.TerzoBackupPhaseSucceeded
		if err := r.setBackupSucceededStatus(ctx, req.NamespacedName, backup.Generation, artifactPath); err != nil {
			return ctrl.Result{}, err
		}
		if !wasSucceeded {
			r.event(backup, corev1.EventTypeNormal, "BackupSucceeded", fmt.Sprintf("Archived Terzo data to %s", artifactPath))
		}
		return ctrl.Result{}, nil
	}
	if job.Status.Failed > 0 {
		msg := fmt.Sprintf("backup Job %s failed", job.Name)
		wasFailed := backup.Status.Phase == databasev1alpha1.TerzoBackupPhaseFailed &&
			hasDegradedReasonAndMessage(backup.Status.Conditions, reasonJobFailed, msg)
		if err := r.setBackupFailedStatus(ctx, req.NamespacedName, backup.Generation, reasonJobFailed, msg); err != nil {
			return ctrl.Result{}, err
		}
		if !wasFailed {
			r.event(backup, corev1.EventTypeWarning, "BackupFailed", msg)
		}
		return ctrl.Result{}, nil
	}

	if err := r.setBackupRunningStatus(ctx, req.NamespacedName, backup.Generation); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueProgressDelay}, nil
}

func (r *TerzoBackupReconciler) ensureBackupFinalizer(ctx context.Context, backup *databasev1alpha1.TerzoBackup) error {
	if controllerutil.ContainsFinalizer(backup, backupCleanupFinalizer) {
		return nil
	}
	controllerutil.AddFinalizer(backup, backupCleanupFinalizer)
	if err := r.Update(ctx, backup); err != nil {
		return fmt.Errorf("add backup cleanup finalizer: %w", err)
	}
	return nil
}

func (r *TerzoBackupReconciler) reconcileBackupDeletion(
	ctx context.Context,
	key types.NamespacedName,
	backup *databasev1alpha1.TerzoBackup,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("terzobackup", key)
	if !controllerutil.ContainsFinalizer(backup, backupCleanupFinalizer) {
		return ctrl.Result{}, nil
	}

	threshold := effectiveStuckCleanupSeconds(backup.Spec.StuckCleanupWarningSeconds)
	stuck, elapsed := evaluateStuckCleanup(backup.DeletionTimestamp, threshold, r.currentTime().UTC())

	activeRestore, err := r.findActiveRestoreForBackup(ctx, backup)
	if err != nil {
		return ctrl.Result{}, err
	}
	if activeRestore != nil {
		msg := fmt.Sprintf("cannot delete backup %s while TerzoRestore %s is active", backup.Name, activeRestore.Name)
		log.Info("backup deletion blocked by active restore", "restore", activeRestore.Name, "reason", msg)
		if !hasDegradedReasonAndMessage(backup.Status.Conditions, reasonBackupInUseByRestore, msg) {
			r.event(backup, corev1.EventTypeWarning, reasonBackupInUseByRestore, msg)
		}
		if stuck {
			r.emitBackupCleanupStuck(backup, elapsed, threshold)
		}
		if statusErr := r.setBackupDeletionBlockedStatus(ctx, key, backup.Generation, msg, stuck, elapsed, threshold); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: requeueProgressDelay}, nil
	}

	if !isDRBackup(backup) && backup.Spec.StorageClaimName != "" && backupDeletionPolicy(backup) == databasev1alpha1.TerzoBackupDeletionPolicyDelete {
		done, res, err := r.reconcileBackupCleanupJob(ctx, key, backup, stuck, elapsed, threshold)
		if err != nil || !done {
			return res, err
		}
	}

	controllerutil.RemoveFinalizer(backup, backupCleanupFinalizer)
	if err := r.Update(ctx, backup); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove backup cleanup finalizer after cleanup: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *TerzoBackupReconciler) findActiveRestoreForBackup(
	ctx context.Context,
	backup *databasev1alpha1.TerzoBackup,
) (*databasev1alpha1.TerzoRestore, error) {
	restores := &databasev1alpha1.TerzoRestoreList{}
	if err := r.List(ctx, restores, client.InNamespace(backup.Namespace)); err != nil {
		return nil, fmt.Errorf("list TerzoRestores in namespace %s: %w", backup.Namespace, err)
	}
	for i := range restores.Items {
		restore := &restores.Items[i]
		if restore.Spec.BackupName != backup.Name {
			continue
		}
		if restore.Status.Phase != databasev1alpha1.TerzoRestorePhaseSucceeded &&
			restore.Status.Phase != databasev1alpha1.TerzoRestorePhaseFailed {
			return restore, nil
		}
	}
	return nil, nil
}

func (r *TerzoBackupReconciler) emitBackupCleanupStuck(backup *databasev1alpha1.TerzoBackup, elapsed time.Duration, threshold int32) {
	prevStuck := apimeta.FindStatusCondition(backup.Status.Conditions, databasev1alpha1.ConditionCleanupStuck)
	if prevStuck == nil || prevStuck.Status != metav1.ConditionTrue {
		r.event(backup, corev1.EventTypeWarning, reasonCleanupStuck,
			fmt.Sprintf("Deletion cleanup for TerzoBackup %s has remained incomplete for %s (>= %ds); continuing retries without dropping finalizer (DS-24 Entry 8)",
				backup.Name, elapsed.Truncate(time.Second), threshold))
	}
}

func (r *TerzoBackupReconciler) reconcileBackupCleanupJob(
	ctx context.Context,
	key types.NamespacedName,
	backup *databasev1alpha1.TerzoBackup,
	stuck bool,
	elapsed time.Duration,
	threshold int32,
) (bool, ctrl.Result, error) {
	cleanupKey := types.NamespacedName{Namespace: backup.Namespace, Name: backupCleanupJobName(backup.Name)}
	cleanupJob := &batchv1.Job{}
	if err := r.Get(ctx, cleanupKey, cleanupJob); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, ctrl.Result{}, fmt.Errorf("get backup cleanup Job %s: %w", cleanupKey, err)
		}
		instance := r.resolveCleanupInstance(ctx, backup)
		cleanupJob = r.desiredBackupCleanupJob(backup, instance)
		if err := controllerutil.SetControllerReference(backup, cleanupJob, r.Scheme); err != nil {
			return false, ctrl.Result{}, fmt.Errorf("set owner reference on backup cleanup Job: %w", err)
		}
		if err := r.Create(ctx, cleanupJob); err != nil {
			r.event(backup, corev1.EventTypeWarning, "CleanupJobCreateFailed", err.Error())
			return false, ctrl.Result{}, fmt.Errorf("create backup cleanup Job %s: %w", cleanupKey, err)
		}
	}

	if cleanupJob.Status.Succeeded > 0 {
		r.event(backup, corev1.EventTypeNormal, "BackupArtifactCleaned", fmt.Sprintf("Removed backup archive %s", backupArtifactPath(backup.Name)))
		return true, ctrl.Result{}, nil
	}
	if cleanupJob.Status.Failed > 0 {
		msg := fmt.Sprintf("backup cleanup Job %s failed; delete the failed Job to retry cleanup or patch spec.deletionPolicy to Retain to release finalizer", cleanupJob.Name)
		wasCleanupFailed := backup.Status.Phase == databasev1alpha1.TerzoBackupPhaseFailed &&
			hasDegradedReasonAndMessage(backup.Status.Conditions, reasonJobFailed, msg)
		if stuck {
			r.emitBackupCleanupStuck(backup, elapsed, threshold)
		}
		if err := r.updateBackupStatus(ctx, key, func(status *databasev1alpha1.TerzoBackupStatus) {
			status.ObservedGeneration = backup.Generation
			status.Phase = databasev1alpha1.TerzoBackupPhaseFailed
			status.EffectiveStuckCleanupWarningSeconds = threshold
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
				Reason: reasonJobFailed, Message: msg, ObservedGeneration: backup.Generation,
			})
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
				Reason: reasonJobFailed, Message: msg, ObservedGeneration: backup.Generation,
			})
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
				Reason: reasonJobFailed, Message: msg, ObservedGeneration: backup.Generation,
			})
			setCleanupStuckCondition(&status.Conditions, stuck, elapsed, threshold, backup.Generation)
		}); err != nil {
			return false, ctrl.Result{}, err
		}
		if !wasCleanupFailed {
			r.event(backup, corev1.EventTypeWarning, "BackupCleanupFailed", msg)
		}
		return false, ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
	}
	if stuck {
		r.emitBackupCleanupStuck(backup, elapsed, threshold)
		if err := r.updateBackupStatus(ctx, key, func(status *databasev1alpha1.TerzoBackupStatus) {
			status.ObservedGeneration = backup.Generation
			status.EffectiveStuckCleanupWarningSeconds = threshold
			setCleanupStuckCondition(&status.Conditions, true, elapsed, threshold, backup.Generation)
		}); err != nil {
			return false, ctrl.Result{}, err
		}
	}
	return false, ctrl.Result{RequeueAfter: requeueProgressDelay}, nil
}

func (r *TerzoBackupReconciler) resolveCleanupInstance(ctx context.Context, backup *databasev1alpha1.TerzoBackup) *databasev1alpha1.Terzo {
	instance := &databasev1alpha1.Terzo{}
	instanceKey := types.NamespacedName{Namespace: backup.Namespace, Name: backup.Spec.InstanceName}
	if err := r.Get(ctx, instanceKey, instance); err != nil || instance.Spec.Image == "" {
		return &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: backup.Spec.InstanceName, Namespace: backup.Namespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: defaultCleanupImage},
		}
	}
	return instance
}

func (r *TerzoBackupReconciler) desiredBackupCleanupJob(
	backup *databasev1alpha1.TerzoBackup,
	instance *databasev1alpha1.Terzo,
) *batchv1.Job {
	labels := labelsForBackup(backup)
	artifactPath := backupArtifactPath(backup.Name)
	return buildRestrictedDataJob(
		backupCleanupJobName(backup.Name),
		backup.Namespace,
		labels,
		instance,
		"backup-cleanup",
		shellCommand(fmt.Sprintf("rm -f %s", artifactPath)),
		"",
		true,
		backup.Spec.StorageClaimName,
		false,
	)
}

func (r *TerzoBackupReconciler) desiredBackupJob(backup *databasev1alpha1.TerzoBackup, instance *databasev1alpha1.Terzo) *batchv1.Job {
	labels := labelsForBackup(backup)
	artifactPath := backupArtifactPath(backup.Name)
	script := fmt.Sprintf("tar -czf %s -C %s .", artifactPath, dataMountPath)
	if backup.Spec.DatabaseName != "" {
		dbUpper := strings.ToUpper(backup.Spec.DatabaseName)
		// Stage a read-only copy of the database directory into writable /tmp/src so
		// `terzo` never collides with the running Terzo Pod's exclusive redb flock
		// while keeping the live data PVC mount ReadOnly=true. Assert non-empty
		// data.redb so CLI errors can never produce a silent empty archive.
		script = fmt.Sprintf(
			"mkdir -p /tmp/src /tmp/stage/%s && cp -R %s/%s /tmp/src/%s && terzo --db-dir /tmp/src -q -c \"open database %s\" -c \"backup database to '/tmp/stage/%s/data.redb'\" && test -s /tmp/stage/%s/data.redb && tar -czf %s -C /tmp/stage %s",
			dbUpper, dataMountPath, dbUpper, dbUpper, dbUpper, dbUpper, dbUpper, artifactPath, dbUpper,
		)
	}
	return buildRestrictedDataJob(
		backupJobName(backup.Name),
		backup.Namespace,
		labels,
		instance,
		"backup",
		shellCommand(script),
		backup.Spec.InstanceName,
		true,
		backup.Spec.StorageClaimName,
		false,
	)
}

const (
	shellBin    = "/bin/sh"
	shellFlagEC = "-ec"
)

func shellCommand(script string) []string {
	return []string{shellBin, shellFlagEC, script}
}

func (r *TerzoBackupReconciler) setBackupRunningStatus(ctx context.Context, key types.NamespacedName, generation int64) error {
	return r.updateBackupStatus(ctx, key, func(status *databasev1alpha1.TerzoBackupStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoBackupPhaseRunning
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionFalse,
			Reason: "JobRunning", Message: "Backup Job is in progress", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionTrue,
			Reason: "Running", Message: "Backup Job has been created and is running", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "No blocking prerequisite or Job failure detected", ObservedGeneration: generation,
		})
	})
}

func (r *TerzoBackupReconciler) setBackupSucceededStatus(ctx context.Context, key types.NamespacedName, generation int64, artifactPath string) error {
	return r.updateBackupStatus(ctx, key, func(status *databasev1alpha1.TerzoBackupStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoBackupPhaseSucceeded
		status.ArtifactPath = artifactPath
		if status.CompletedAt == nil {
			now := metav1.Now()
			status.CompletedAt = &now
		}
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionAvailable, Status: metav1.ConditionTrue,
			Reason: "BackupSucceeded", Message: "Backup Job completed and archive is stored on backup PVC", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: "Completed", Message: "Backup Job finished", ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionFalse,
			Reason: reasonAsExpected, Message: "Backup completed without errors", ObservedGeneration: generation,
		})
	})
}

func (r *TerzoBackupReconciler) setBackupFailedStatus(ctx context.Context, key types.NamespacedName, generation int64, reason, message string) error {
	return r.updateBackupStatus(ctx, key, func(status *databasev1alpha1.TerzoBackupStatus) {
		status.ObservedGeneration = generation
		status.Phase = databasev1alpha1.TerzoBackupPhaseFailed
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

func (r *TerzoBackupReconciler) setBackupDeletionBlockedStatus(ctx context.Context, key types.NamespacedName, generation int64, message string, stuck bool, elapsed time.Duration, threshold int32) error {
	return r.updateBackupStatus(ctx, key, func(status *databasev1alpha1.TerzoBackupStatus) {
		status.ObservedGeneration = generation
		status.EffectiveStuckCleanupWarningSeconds = threshold
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
			Reason: reasonBackupInUseByRestore, Message: message, ObservedGeneration: generation,
		})
		apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
			Reason: reasonBackupInUseByRestore, Message: message, ObservedGeneration: generation,
		})
		setCleanupStuckCondition(&status.Conditions, stuck, elapsed, threshold, generation)
	})
}

func (r *TerzoBackupReconciler) updateBackupStatus(ctx context.Context, key types.NamespacedName, mutate func(*databasev1alpha1.TerzoBackupStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &databasev1alpha1.TerzoBackup{}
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

func (r *TerzoBackupReconciler) event(backup *databasev1alpha1.TerzoBackup, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, nil, eventType, reason, reason, "%s", message)
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *TerzoBackupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&databasev1alpha1.TerzoBackup{}).
		Owns(&batchv1.Job{}).
		Watches(&databasev1alpha1.TerzoRestore{}, handler.EnqueueRequestsFromMapFunc(r.requestsForRestore)).
		Named("terzobackup").
		Complete(r)
}

func (r *TerzoBackupReconciler) requestsForRestore(_ context.Context, object client.Object) []reconcile.Request {
	restore, ok := object.(*databasev1alpha1.TerzoRestore)
	if !ok || restore.Spec.BackupName == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: restore.Namespace,
			Name:      restore.Spec.BackupName,
		},
	}}
}

func backupDeletionPolicy(backup *databasev1alpha1.TerzoBackup) databasev1alpha1.TerzoBackupDeletionPolicy {
	if backup.Spec.DeletionPolicy == "" {
		return databasev1alpha1.TerzoBackupDeletionPolicyRetain
	}
	return backup.Spec.DeletionPolicy
}

func backupJobName(backupName string) string {
	return fmt.Sprintf("terzobackup-%s", backupName)
}

func backupCleanupJobName(backupName string) string {
	return fmt.Sprintf("terzobackup-cleanup-%s", backupName)
}

func backupArtifactPath(backupName string) string {
	return fmt.Sprintf("/backup/%s.tar.gz", backupName)
}

func dataPVCName(instanceName string) string {
	return fmt.Sprintf("%s-%s-0", dataVolumeName, instanceName)
}

func labelsForBackup(backup *databasev1alpha1.TerzoBackup) map[string]string {
	return map[string]string{
		labelAppName:               "terzo-backup",
		labelAppInstance:           backup.Name,
		labelAppManagedBy:          fieldOwner,
		labelTerzoInstance:         backup.Spec.InstanceName,
		"database.terzo.io/backup": backup.Name,
	}
}

func hasDegradedReasonAndMessage(conditions []metav1.Condition, reason, message string) bool {
	cond := apimeta.FindStatusCondition(conditions, databasev1alpha1.ConditionDegraded)
	return cond != nil && cond.Reason == reason && cond.Message == message
}

func buildRestrictedDataJob(
	jobName, namespace string,
	labels map[string]string,
	instance *databasev1alpha1.Terzo,
	containerName string,
	command []string,
	instanceName string,
	dataReadOnly bool,
	storageClaimName string,
	backupReadOnly bool,
) *batchv1.Job {
	nonRootUser := int64(65532)
	readOnlyRoot := true
	allowPrivilegeEscalation := false
	runAsNonRoot := true
	automountToken := false
	backoffLimit := int32(1)

	volumeMounts := make([]corev1.VolumeMount, 0, 3)
	volumes := make([]corev1.Volume, 0, 3)
	if instanceName != "" {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      dataVolumeName,
			MountPath: dataMountPath,
			ReadOnly:  dataReadOnly,
		})
		volumes = append(volumes, corev1.Volume{
			Name: dataVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: dataPVCName(instanceName),
					ReadOnly:  dataReadOnly,
				},
			},
		})
	}
	volumeMounts = append(volumeMounts,
		corev1.VolumeMount{Name: backupVolumeName, MountPath: backupMountPath, ReadOnly: backupReadOnly},
		corev1.VolumeMount{Name: tmpVolumeName, MountPath: tmpMountPath},
	)
	volumes = append(volumes,
		corev1.Volume{
			Name: backupVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: storageClaimName,
					ReadOnly:  backupReadOnly,
				},
			},
		},
		corev1.Volume{
			Name:         tmpVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	)

	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: apiVersionBatchV1, Kind: kindJob},
		ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: &automountToken,
					RestartPolicy:                corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   &runAsNonRoot,
						RunAsUser:      &nonRootUser,
						RunAsGroup:     &nonRootUser,
						FSGroup:        &nonRootUser,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:            containerName,
						Image:           instance.Spec.Image,
						ImagePullPolicy: pullPolicy(instance),
						Command:         command,
						Resources:       effectiveResources(instance),
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: &allowPrivilegeEscalation,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapability}},
							ReadOnlyRootFilesystem:   &readOnlyRoot,
							RunAsNonRoot:             &runAsNonRoot,
							RunAsUser:                &nonRootUser,
							RunAsGroup:               &nonRootUser,
						},
						VolumeMounts: volumeMounts,
					}},
					Volumes: volumes,
				},
			},
		},
	}
}
