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
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	flagArchiveStore            = "--archive-store"
	flagArchiveIntervalMs       = "--archive-interval-ms"
	flagBaseBackupIntervalSecs  = "--base-backup-interval-secs"
	flagArchiveRetentionBackups = "--archive-retention-backups"
	flagArchiveAllowPrimary     = "--archive-allow-primary"
	flagTargetTime              = "--target-time"
	flagTargetLSN               = "--target-lsn"
	flagTargetLatest            = "--target-latest"
	recoveryPointLatest         = "latest"
	reasonInstanceNotSuspended  = "InstanceNotSuspended"
)

// HAArchiveProbe mirrors the optional `archive` object inside Terzo's `GET /role` JSON.
type HAArchiveProbe struct {
	Enabled                 bool   `json:"enabled"`
	ArchivingHere           bool   `json:"archiving_here"`
	ArchivedLSN             int64  `json:"archived_lsn"`
	LastBaseBackupID        string `json:"last_base_backup_id,omitempty"`
	LastBaseBackupLSN       int64  `json:"last_base_backup_lsn"`
	EarliestRecoverableTsMs *int64 `json:"earliest_recoverable_ts_ms,omitempty"`
	LatestRecoverableTsMs   *int64 `json:"latest_recoverable_ts_ms,omitempty"`
}

func hasArchiveBackup(instance *databasev1alpha1.Terzo) bool {
	return instance.Spec.Backup != nil &&
		instance.Spec.Backup.ArchiveStore != nil &&
		strings.TrimSpace(instance.Spec.Backup.ArchiveStore.URL) != ""
}

func archiveCredentialsSecretName(instance *databasev1alpha1.Terzo) string {
	if !hasArchiveBackup(instance) {
		return ""
	}
	return instance.Spec.Backup.ArchiveStore.CredentialsSecretName
}

func appendArchiveFlags(instance *databasev1alpha1.Terzo, args []string) []string {
	if !hasArchiveBackup(instance) {
		return args
	}
	b := instance.Spec.Backup
	args = append(args, flagArchiveStore, b.ArchiveStore.URL)
	if b.ArchiveIntervalMs != nil {
		args = append(args, flagArchiveIntervalMs, strconv.FormatInt(*b.ArchiveIntervalMs, 10))
	}
	if b.BaseBackupIntervalSecs != nil {
		args = append(args, flagBaseBackupIntervalSecs, strconv.FormatInt(*b.BaseBackupIntervalSecs, 10))
	}
	if b.RetentionBackups != nil {
		args = append(args, flagArchiveRetentionBackups, strconv.Itoa(int(*b.RetentionBackups)))
	}
	if b.StandbyOnly != nil && !*b.StandbyOnly {
		args = append(args, flagArchiveAllowPrimary)
	}
	return args
}

func appendArchiveEnv(
	instance *databasev1alpha1.Terzo,
	envVars []corev1.EnvVar,
	envFrom []corev1.EnvFromSource,
) ([]corev1.EnvVar, []corev1.EnvFromSource) {
	if !hasArchiveBackup(instance) {
		return envVars, envFrom
	}
	extraVars, extraFrom := objectStoreEnv(instance.Spec.Backup.ArchiveStore)
	existingEnv := make(map[string]bool, len(envVars))
	for _, ev := range envVars {
		existingEnv[ev.Name] = true
	}
	for _, ev := range extraVars {
		if !existingEnv[ev.Name] {
			envVars = append(envVars, ev)
			existingEnv[ev.Name] = true
		}
	}
	existingSecret := make(map[string]bool, len(envFrom))
	for _, ef := range envFrom {
		if ef.SecretRef != nil {
			existingSecret[ef.SecretRef.Name] = true
		}
	}
	for _, ef := range extraFrom {
		if ef.SecretRef != nil && !existingSecret[ef.SecretRef.Name] {
			envFrom = append(envFrom, ef)
			existingSecret[ef.SecretRef.Name] = true
		}
	}
	return envVars, envFrom
}

func mergeHAArchiveProbe(obs *haObservedState, probe *HARoleProbe) {
	if probe == nil || probe.Archive == nil || !probe.Archive.Enabled {
		return
	}
	a := probe.Archive
	if obs.archive == nil {
		obs.archive = &databasev1alpha1.TerzoArchiveStatus{Enabled: true}
	}
	if a.ArchivedLSN > obs.archive.ArchivedLSN {
		obs.archive.ArchivedLSN = a.ArchivedLSN
	}
	if a.LastBaseBackupID != "" {
		obs.archive.LastBaseBackupID = a.LastBaseBackupID
	}
	if a.EarliestRecoverableTsMs != nil && *a.EarliestRecoverableTsMs > 0 {
		ts := time.UnixMilli(*a.EarliestRecoverableTsMs).UTC().Format(time.RFC3339)
		if obs.archive.EarliestRecoverableTime == "" || ts < obs.archive.EarliestRecoverableTime {
			obs.archive.EarliestRecoverableTime = ts
		}
	}
	if a.LatestRecoverableTsMs != nil && *a.LatestRecoverableTsMs > 0 {
		ts := time.UnixMilli(*a.LatestRecoverableTsMs).UTC().Format(time.RFC3339)
		if obs.archive.LatestRecoverableTime == "" || ts > obs.archive.LatestRecoverableTime {
			obs.archive.LatestRecoverableTime = ts
		}
	}
}

func effectiveArchiveStatus(instance *databasev1alpha1.Terzo, obs haObservedState) *databasev1alpha1.TerzoArchiveStatus {
	if !hasArchiveBackup(instance) {
		return nil
	}
	if obs.archive != nil {
		return obs.archive.DeepCopy()
	}
	return &databasev1alpha1.TerzoArchiveStatus{Enabled: true}
}

// ---- Off-Cluster DR Backup Helpers (`TerzoBackup.spec.objectStore`) ----

func isDRBackup(backup *databasev1alpha1.TerzoBackup) bool {
	return backup.Spec.ObjectStore != nil
}

func resolveBackupArtifactPath(backup *databasev1alpha1.TerzoBackup) string {
	if isDRBackup(backup) {
		base := strings.TrimRight(backup.Spec.ObjectStore.URL, "/")
		if backup.Spec.DatabaseName != "" {
			return fmt.Sprintf("%s/%s", base, strings.ToUpper(backup.Spec.DatabaseName))
		}
		return base
	}
	return backupArtifactPath(backup.Name)
}

func validateDRBackupPrerequisites(ctx context.Context, cl client.Client, backup *databasev1alpha1.TerzoBackup) error {
	if backup.Spec.ObjectStore == nil {
		return nil
	}
	if strings.TrimSpace(backup.Spec.ObjectStore.URL) == "" {
		return fmt.Errorf("spec.objectStore.url must be non-empty for off-cluster DR backup")
	}
	if strings.TrimSpace(backup.Spec.DatabaseName) == "" {
		return fmt.Errorf("spec.databaseName is required when spec.objectStore is configured for off-cluster DR backup")
	}
	if secName := backup.Spec.ObjectStore.CredentialsSecretName; secName != "" {
		secret := &corev1.Secret{}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: secName}, secret); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("objectStore credentials secret %s is missing", secName)
			}
			return fmt.Errorf("read objectStore credentials secret %s: %w", secName, err)
		}
	}
	return nil
}

func desiredDRBackupJob(backup *databasev1alpha1.TerzoBackup, instance *databasev1alpha1.Terzo) *batchv1.Job {
	labels := labelsForBackup(backup)
	// Stage a read-only copy of the database directory into writable /tmp so
	// `terzo dr-backup` (which opens redb with an exclusive lock) never fails
	// with EROFS on the read-only data PVC mount or collides with the running
	// Terzo StatefulSet Pod's flock.
	dbUpper := strings.ToUpper(strings.TrimSpace(backup.Spec.DatabaseName))
	script := `set -eu
mkdir -p /tmp/dr-snap
cp -R "$1/$2" "/tmp/dr-snap/$2"
exec /usr/local/bin/terzo dr-backup --db-dir /tmp/dr-snap --db "$2" --archive-store "$3" --json`
	args := []string{
		script,
		"terzo-dr-backup",
		dataMountPath,
		dbUpper,
		backup.Spec.ObjectStore.URL,
	}
	return buildRestrictedObjectStoreJob(
		backupJobName(backup.Name),
		backup.Namespace,
		labels,
		instance,
		"dr-backup",
		[]string{shellBin, shellFlagEC},
		args,
		backup.Spec.InstanceName,
		true,
		backup.Spec.ObjectStore,
	)
}

// ---- Point-in-Time Recovery Helpers (`TerzoRestore.spec.pointInTime`, UC-PITR) ----

type resolvedPITRPlan struct {
	archiveStore  *databasev1alpha1.TerzoObjectStoreSpec
	dbName        string
	recoveryPoint string
	targetArgs    []string
	restoredFrom  string
}

func parsePITRTarget(pitr *databasev1alpha1.TerzoPointInTimeSpec) (string, []string, error) {
	if strings.TrimSpace(pitr.DatabaseName) == "" {
		return "", nil, fmt.Errorf("spec.pointInTime.databaseName is required")
	}
	modes := 0
	if pitr.TargetTime != "" {
		modes++
	}
	if pitr.TargetLSN != nil {
		modes++
	}
	if pitr.TargetLatest {
		modes++
	}
	if modes != 1 {
		return "", nil, fmt.Errorf("spec.pointInTime must set exactly one of targetTime, targetLsn, or targetLatest")
	}
	if pitr.TargetTime != "" {
		if _, err := time.Parse(time.RFC3339Nano, pitr.TargetTime); err != nil {
			return "", nil, fmt.Errorf("spec.pointInTime.targetTime %q is not a valid RFC 3339 timestamp: %w", pitr.TargetTime, err)
		}
		return "time=" + pitr.TargetTime, []string{flagTargetTime, pitr.TargetTime}, nil
	}
	if pitr.TargetLSN != nil {
		if *pitr.TargetLSN < 1 {
			return "", nil, fmt.Errorf("spec.pointInTime.targetLsn must be >= 1")
		}
		lsnStr := strconv.FormatInt(*pitr.TargetLSN, 10)
		return "lsn=" + lsnStr, []string{flagTargetLSN, lsnStr}, nil
	}
	return recoveryPointLatest, []string{flagTargetLatest}, nil
}

func validatePITRRestorePrerequisites(
	ctx context.Context,
	cl client.Client,
	restore *databasev1alpha1.TerzoRestore,
) (*databasev1alpha1.Terzo, *resolvedPITRPlan, string, error) {
	pitr := restore.Spec.PointInTime
	recoveryPoint, targetArgs, err := parsePITRTarget(pitr)
	if err != nil {
		return nil, nil, reasonPrerequisiteMissing, err
	}

	instance := &databasev1alpha1.Terzo{}
	instanceKey := types.NamespacedName{Namespace: restore.Namespace, Name: restore.Spec.InstanceName}
	if err := cl.Get(ctx, instanceKey, instance); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, reasonPrerequisiteMissing, fmt.Errorf("target Terzo instance %s is missing", restore.Spec.InstanceName)
		}
		return nil, nil, reasonPrerequisiteMissing, fmt.Errorf("read Terzo instance %s: %w", restore.Spec.InstanceName, err)
	}

	// PITR-5 target preparation & replay safety posture: never overwrite live running DB files.
	if !instance.Spec.Suspended {
		return nil, nil, reasonInstanceNotSuspended, fmt.Errorf(
			"target Terzo instance %s must be suspended (spec.suspended=true) before in-place PITR to %s",
			restore.Spec.InstanceName, recoveryPoint,
		)
	}

	// PITR-3 archive prerequisite resolution: explicit override -> referenced backup -> instance spec.backup.archiveStore.
	archiveStore, err := resolvePITRArchiveStore(ctx, cl, restore, instance)
	if err != nil {
		return nil, nil, reasonPrerequisiteMissing, err
	}
	if archiveStore.CredentialsSecretName != "" {
		secret := &corev1.Secret{}
		secKey := types.NamespacedName{Namespace: restore.Namespace, Name: archiveStore.CredentialsSecretName}
		if err := cl.Get(ctx, secKey, secret); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil, reasonPrerequisiteMissing, fmt.Errorf("PITR archive credentials secret %s is missing", archiveStore.CredentialsSecretName)
			}
			return nil, nil, reasonPrerequisiteMissing, fmt.Errorf("read PITR archive credentials secret %s: %w", archiveStore.CredentialsSecretName, err)
		}
	}

	dbUpper := strings.ToUpper(pitr.DatabaseName)
	restoredFrom := fmt.Sprintf("%s/%s@%s", strings.TrimRight(archiveStore.URL, "/"), dbUpper, recoveryPoint)
	plan := &resolvedPITRPlan{
		archiveStore:  archiveStore,
		dbName:        dbUpper,
		recoveryPoint: recoveryPoint,
		targetArgs:    targetArgs,
		restoredFrom:  restoredFrom,
	}
	return instance, plan, "", nil
}

func resolvePITRArchiveStore(
	ctx context.Context,
	cl client.Client,
	restore *databasev1alpha1.TerzoRestore,
	instance *databasev1alpha1.Terzo,
) (*databasev1alpha1.TerzoObjectStoreSpec, error) {
	if restore.Spec.PointInTime.ArchiveStore != nil && strings.TrimSpace(restore.Spec.PointInTime.ArchiveStore.URL) != "" {
		return restore.Spec.PointInTime.ArchiveStore, nil
	}
	if restore.Spec.BackupName != "" {
		backup := &databasev1alpha1.TerzoBackup{}
		backupKey := types.NamespacedName{Namespace: restore.Namespace, Name: restore.Spec.BackupName}
		if err := cl.Get(ctx, backupKey, backup); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("source TerzoBackup %s is missing", restore.Spec.BackupName)
			}
			return nil, fmt.Errorf("read TerzoBackup %s: %w", restore.Spec.BackupName, err)
		}
		if backup.Spec.ObjectStore != nil && strings.TrimSpace(backup.Spec.ObjectStore.URL) != "" {
			return backup.Spec.ObjectStore, nil
		}
	}
	if hasArchiveBackup(instance) {
		return instance.Spec.Backup.ArchiveStore, nil
	}
	return nil, fmt.Errorf(
		"PITR requires an off-cluster WAL archive store: set spec.pointInTime.archiveStore or configure spec.backup.archiveStore on Terzo %s",
		instance.Name,
	)
}

func desiredPITRRestoreJob(
	restore *databasev1alpha1.TerzoRestore,
	instance *databasev1alpha1.Terzo,
	plan *resolvedPITRPlan,
) *batchv1.Job {
	labels := labelsForRestore(restore)
	args := make([]string, 0, 8+len(plan.targetArgs))
	args = append(args,
		"restore-pitr",
		flagArchiveStore, plan.archiveStore.URL,
		"--db", plan.dbName,
		"--target-dir", dataMountPath,
	)
	args = append(args, plan.targetArgs...)
	args = append(args, "--json")

	return buildRestrictedObjectStoreJob(
		restoreJobName(restore.Name),
		restore.Namespace,
		labels,
		instance,
		"pitr-restore",
		[]string{"/usr/local/bin/terzo"},
		args,
		restore.Spec.InstanceName,
		false,
		plan.archiveStore,
	)
}

func buildRestrictedObjectStoreJob(
	jobName, namespace string,
	labels map[string]string,
	instance *databasev1alpha1.Terzo,
	containerName string,
	command, args []string,
	instanceName string,
	dataReadOnly bool,
	objStore *databasev1alpha1.TerzoObjectStoreSpec,
) *batchv1.Job {
	nonRootUser := int64(65532)
	readOnlyRoot := true
	allowPrivilegeEscalation := false
	runAsNonRoot := true
	automountToken := false
	backoffLimit := int32(1)
	envVars, envFrom := objectStoreEnv(objStore)

	volumeMounts := []corev1.VolumeMount{
		{Name: dataVolumeName, MountPath: dataMountPath, ReadOnly: dataReadOnly},
		{Name: tmpVolumeName, MountPath: tmpMountPath},
	}
	volumes := []corev1.Volume{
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
			Name:         tmpVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	}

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
						Args:            args,
						Env:             envVars,
						EnvFrom:         envFrom,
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
