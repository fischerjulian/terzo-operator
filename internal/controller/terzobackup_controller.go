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
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	backupVolumeName          = "backup"
	dataMountPath             = "/var/lib/terzo"
	backupMountPath           = "/backup"
	reasonPrerequisiteMissing = "PrerequisiteMissing"
	reasonAsExpected          = "AsExpected"
	reasonJobFailed           = "JobFailed"
	labelAppName              = "app.kubernetes.io/name"
	labelAppInstance          = "app.kubernetes.io/instance"
	labelAppManagedBy         = "app.kubernetes.io/managed-by"
	labelTerzoInstance        = "database.terzo.io/instance"
)

// TerzoBackupReconciler reconciles a TerzoBackup object.
type TerzoBackupReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackups/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackups/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch

// Reconcile drives one TerzoBackup toward completion via an owned restricted batch/v1 Job.
func (r *TerzoBackupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("terzobackup", req.NamespacedName)
	backup := &databasev1alpha1.TerzoBackup{}
	if err := r.Get(ctx, req.NamespacedName, backup); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	instance := &databasev1alpha1.Terzo{}
	instanceKey := types.NamespacedName{Namespace: backup.Namespace, Name: backup.Spec.InstanceName}
	if err := r.Get(ctx, instanceKey, instance); err != nil {
		msg := fmt.Sprintf("target Terzo instance %s is missing", backup.Spec.InstanceName)
		if !apierrors.IsNotFound(err) {
			msg = fmt.Sprintf("read Terzo instance %s: %v", backup.Spec.InstanceName, err)
		}
		log.Info("backup blocked by missing prerequisite", "reason", msg)
		r.event(backup, corev1.EventTypeWarning, reasonPrerequisiteMissing, msg)
		if statusErr := r.setBackupFailedStatus(ctx, req.NamespacedName, backup.Generation, reasonPrerequisiteMissing, msg); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	jobKey := types.NamespacedName{Namespace: backup.Namespace, Name: backupJobName(backup.Name)}
	job := &batchv1.Job{}
	if err := r.Get(ctx, jobKey, job); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get backup Job %s: %w", jobKey, err)
		}
		job = r.desiredBackupJob(backup, instance)
		if err := controllerutil.SetControllerReference(backup, job, r.Scheme); err != nil {
			return ctrl.Result{}, fmt.Errorf("set owner reference on backup Job: %w", err)
		}
		if err := r.Create(ctx, job); err != nil {
			r.event(backup, corev1.EventTypeWarning, "JobCreateFailed", err.Error())
			return ctrl.Result{}, fmt.Errorf("create backup Job %s: %w", jobKey, err)
		}
	}

	artifactPath := backupArtifactPath(backup.Name)
	if job.Status.Succeeded > 0 {
		if err := r.setBackupSucceededStatus(ctx, req.NamespacedName, backup.Generation, artifactPath); err != nil {
			return ctrl.Result{}, err
		}
		r.event(backup, corev1.EventTypeNormal, "BackupSucceeded", fmt.Sprintf("Archived Terzo data to %s", artifactPath))
		return ctrl.Result{}, nil
	}
	if job.Status.Failed > 0 {
		msg := fmt.Sprintf("backup Job %s failed", job.Name)
		if err := r.setBackupFailedStatus(ctx, req.NamespacedName, backup.Generation, reasonJobFailed, msg); err != nil {
			return ctrl.Result{}, err
		}
		r.event(backup, corev1.EventTypeWarning, "BackupFailed", msg)
		return ctrl.Result{}, nil
	}

	if err := r.setBackupRunningStatus(ctx, req.NamespacedName, backup.Generation); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

func (r *TerzoBackupReconciler) desiredBackupJob(backup *databasev1alpha1.TerzoBackup, instance *databasev1alpha1.Terzo) *batchv1.Job {
	labels := labelsForBackup(backup)
	artifactPath := backupArtifactPath(backup.Name)
	command := []string{
		"/bin/sh", "-ec",
		fmt.Sprintf("tar -czf %s -C %s .", artifactPath, dataMountPath),
	}
	return buildRestrictedDataJob(
		backupJobName(backup.Name),
		backup.Namespace,
		labels,
		instance,
		"backup",
		command,
		backup.Spec.InstanceName,
		true,
		backup.Spec.StorageClaimName,
		false,
	)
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
		Named("terzobackup").
		Complete(r)
}

func backupJobName(backupName string) string {
	return fmt.Sprintf("terzobackup-%s", backupName)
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

	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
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
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
							ReadOnlyRootFilesystem:   &readOnlyRoot,
							RunAsNonRoot:             &runAsNonRoot,
							RunAsUser:                &nonRootUser,
							RunAsGroup:               &nonRootUser,
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: dataVolumeName, MountPath: dataMountPath, ReadOnly: dataReadOnly},
							{Name: backupVolumeName, MountPath: backupMountPath, ReadOnly: backupReadOnly},
							{Name: tmpVolumeName, MountPath: "/tmp"},
						},
					}},
					Volumes: []corev1.Volume{
						{
							Name: dataVolumeName,
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: dataPVCName(instanceName),
									ReadOnly:  dataReadOnly,
								},
							},
						},
						{
							Name: backupVolumeName,
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: storageClaimName,
									ReadOnly:  backupReadOnly,
								},
							},
						},
						{
							Name:         tmpVolumeName,
							VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
						},
					},
				},
			},
		},
	}
}
