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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	bootstrapInitContainerName  = "terzo-bootstrap"
	bootstrapBackupVolumeName   = "bootstrap-backup"
	bootstrapDoneSentinelPath   = "/var/lib/terzo/.terzo-bootstrap-done"
	reasonInvalidBootstrapSpec  = "InvalidBootstrapSpec"
	reasonBootstrapBlocked      = "BootstrapCompatibilityBlocked"
	reasonBootstrapTransferring = "BootstrapTransferring"
	reasonBootstrapVerifying    = "BootstrapVerifying"
	reasonBootstrapVerified     = "BootstrapVerified"
	reasonBootstrapCutoverDone  = "BootstrapCutoverCompleted"
	reasonBootstrapFailed       = "BootstrapFailed"
	topologyStandalone          = "standalone"
	topologyHA                  = "ha"

	cutoverStateNotApplicable    = "not-applicable"
	cutoverStateSideBySideReady  = "side-by-side-ready"
	cutoverStateAwaitingApproval = "awaiting-approval"
	cutoverStateCompleted        = "completed"

	sourcePostureCoexistingActive   = "coexisting-active"
	sourcePostureRetainedActive     = "retained-active"
	sourcePostureSuspendedOnCutover = "suspended-on-cutover"
	sourcePostureExternalArchive    = "external-archive"
	rollbackDeleteTarget            = "delete-target-source-untouched"
)

type resolvedBootstrapPlan struct {
	mode               databasev1alpha1.TerzoBootstrapMode
	posture            databasev1alpha1.TerzoBootstrapPosture
	transferPath       databasev1alpha1.TerzoBootstrapTransferPath
	sourceRetention    databasev1alpha1.TerzoBootstrapSourceRetention
	sourceInstanceName string
	sourceRef          string
	sourceImage        string
	targetImage        string
	topologyTransition string
	warnings           []string
	alreadyMaterialize bool
	backupPVCName      string
	backupArtifactPath string
	archiveStore       *databasev1alpha1.TerzoObjectStoreSpec
	pitrDBUpper        string
	pitrTargetArgs     []string
	pitrRecoveryPoint  string
}

type bootstrapEvaluation struct {
	status       *databasev1alpha1.TerzoBootstrapStatus
	ready        bool
	reason       string
	message      string
	requeueAfter time.Duration
}

func hasBootstrap(instance *databasev1alpha1.Terzo) bool {
	return instance.Spec.BootstrapFrom != nil
}

func effectiveBootstrapPosture(b *databasev1alpha1.TerzoBootstrapFromSpec) databasev1alpha1.TerzoBootstrapPosture {
	if b == nil || b.Posture == "" {
		return databasev1alpha1.TerzoBootstrapPostureSideBySide
	}
	return b.Posture
}

func effectiveBootstrapRetention(b *databasev1alpha1.TerzoBootstrapFromSpec) databasev1alpha1.TerzoBootstrapSourceRetention {
	if b == nil || b.SourceRetentionPolicy == "" {
		return databasev1alpha1.TerzoBootstrapSourceRetain
	}
	return b.SourceRetentionPolicy
}

func bootstrapCredentialsSecretName(instance *databasev1alpha1.Terzo) string {
	if !hasBootstrap(instance) || instance.Spec.BootstrapFrom.ArchiveStore == nil {
		return ""
	}
	return instance.Spec.BootstrapFrom.ArchiveStore.CredentialsSecretName
}

func instanceTopologyLabel(instance *databasev1alpha1.Terzo) string {
	if isHAEnabled(instance) {
		return topologyHA
	}
	return topologyStandalone
}

func parseBootstrapPITR(pitr *databasev1alpha1.TerzoBootstrapPITRSpec) (string, []string, error) {
	if pitr == nil || strings.TrimSpace(pitr.DatabaseName) == "" {
		return "", nil, fmt.Errorf("spec.bootstrapFrom.pointInTime.databaseName is required when transferPath=object-store-pitr")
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
		return "", nil, fmt.Errorf("spec.bootstrapFrom.pointInTime must set exactly one of targetTime, targetLsn, or targetLatest")
	}
	if pitr.TargetTime != "" {
		if _, err := time.Parse(time.RFC3339Nano, pitr.TargetTime); err != nil {
			return "", nil, fmt.Errorf("spec.bootstrapFrom.pointInTime.targetTime %q is not valid RFC 3339: %w", pitr.TargetTime, err)
		}
		return "time=" + pitr.TargetTime, []string{flagTargetTime, pitr.TargetTime}, nil
	}
	if pitr.TargetLSN != nil {
		if *pitr.TargetLSN < 1 {
			return "", nil, fmt.Errorf("spec.bootstrapFrom.pointInTime.targetLsn must be >= 1")
		}
		lsn := strconv.FormatInt(*pitr.TargetLSN, 10)
		return "lsn=" + lsn, []string{flagTargetLSN, lsn}, nil
	}
	return recoveryPointLatest, []string{flagTargetLatest}, nil
}

// resolveBootstrapPlan validates FCM-1..FCM-4 intent, compatibility, and transfer-path prerequisites.
// Returns (plan, blockReason, blockMsg, err). A non-empty blockReason halts workload apply visibly.
func (r *TerzoReconciler) resolveBootstrapPlan(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
) (*resolvedBootstrapPlan, string, string, error) {
	if !hasBootstrap(instance) {
		return nil, "", "", nil
	}
	bf := instance.Spec.BootstrapFrom
	posture := effectiveBootstrapPosture(bf)
	retention := effectiveBootstrapRetention(bf)

	if posture == databasev1alpha1.TerzoBootstrapPostureCutover && bf.Mode != databasev1alpha1.TerzoBootstrapModeMigration {
		return nil, reasonInvalidBootstrapSpec,
			fmt.Sprintf("spec.bootstrapFrom.posture=cutover is only permitted when mode=migration, got mode=%q (FCM-1/FCM-2)", bf.Mode), nil
	}
	if retention == databasev1alpha1.TerzoBootstrapSourceSuspendOnCutover &&
		(bf.Mode != databasev1alpha1.TerzoBootstrapModeMigration ||
			posture != databasev1alpha1.TerzoBootstrapPostureCutover ||
			strings.TrimSpace(bf.SourceInstanceName) == "") {
		return nil, reasonInvalidBootstrapSpec,
			"spec.bootstrapFrom.sourceRetentionPolicy=suspend-on-cutover requires mode=migration, posture=cutover, and sourceInstanceName (FCM-8)", nil
	}
	if strings.TrimSpace(bf.SourceInstanceName) == instance.Name {
		return nil, reasonInvalidBootstrapSpec,
			fmt.Sprintf("spec.bootstrapFrom.sourceInstanceName %q cannot reference the target instance itself", bf.SourceInstanceName), nil
	}

	alreadyMat := instance.Status.Bootstrap != nil && instance.Status.Bootstrap.DataMaterialized
	plan := &resolvedBootstrapPlan{
		mode:               bf.Mode,
		posture:            posture,
		transferPath:       bf.TransferPath,
		sourceRetention:    retention,
		sourceInstanceName: strings.TrimSpace(bf.SourceInstanceName),
		targetImage:        instance.Spec.Image,
		alreadyMaterialize: alreadyMat,
	}

	var sourceInst *databasev1alpha1.Terzo
	if plan.sourceInstanceName != "" {
		src := &databasev1alpha1.Terzo{}
		err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: plan.sourceInstanceName}, src)
		if err != nil {
			if apierrors.IsNotFound(err) {
				if !alreadyMat {
					return nil, reasonBootstrapBlocked,
						fmt.Sprintf("source Terzo instance %s not found in namespace %s (FCM-3)", plan.sourceInstanceName, instance.Namespace), nil
				}
			} else {
				return nil, "", "", fmt.Errorf("read source Terzo %s: %w", plan.sourceInstanceName, err)
			}
		} else {
			sourceInst = src
		}
	}

	if reason, msg := validateBootstrapCompatibility(instance, bf, sourceInst, plan); reason != "" {
		return nil, reason, msg, nil
	}

	switch bf.TransferPath {
	case databasev1alpha1.TerzoBootstrapTransferBackupPVC:
		reason, msg, err := r.resolveBackupPVCBootstrap(ctx, instance, bf, plan)
		if err != nil || reason != "" {
			return nil, reason, msg, err
		}
	case databasev1alpha1.TerzoBootstrapTransferObjectStorePITR:
		reason, msg, err := r.resolveObjectStoreBootstrap(ctx, instance, bf, sourceInst, plan)
		if err != nil || reason != "" {
			return nil, reason, msg, err
		}
	default:
		return nil, reasonInvalidBootstrapSpec, fmt.Sprintf("unsupported bootstrap transferPath %q", bf.TransferPath), nil
	}

	return plan, "", "", nil
}

func validateBootstrapCompatibility(
	instance *databasev1alpha1.Terzo,
	bf *databasev1alpha1.TerzoBootstrapFromSpec,
	sourceInst *databasev1alpha1.Terzo,
	plan *resolvedBootstrapPlan,
) (string, string) {
	targetTopo := instanceTopologyLabel(instance)
	if sourceInst == nil {
		if instance.Status.Bootstrap != nil && instance.Status.Bootstrap.TopologyTransition != "" {
			plan.topologyTransition = instance.Status.Bootstrap.TopologyTransition
			plan.sourceImage = instance.Status.Bootstrap.SourceImage
		} else {
			plan.topologyTransition = "external-artifact->" + targetTopo
		}
		return "", ""
	}

	plan.sourceImage = sourceInst.Spec.Image
	sourceTopo := instanceTopologyLabel(sourceInst)
	plan.topologyTransition = sourceTopo + "->" + targetTopo

	if plan.alreadyMaterialize {
		if instance.Status.Bootstrap != nil {
			plan.warnings = append(plan.warnings, instance.Status.Bootstrap.CompatibilityWarnings...)
		}
		return "", ""
	}

	if sourceInst.Spec.Image != instance.Spec.Image {
		if !bf.AllowCrossVersion {
			return reasonBootstrapBlocked, fmt.Sprintf(
				"cross-version %s from %s (%s -> %s) requires spec.bootstrapFrom.allowCrossVersion=true (FCM-3)",
				bf.Mode, sourceInst.Name, sourceInst.Spec.Image, instance.Spec.Image,
			)
		}
		plan.warnings = append(plan.warnings, fmt.Sprintf("cross-version image transition authorized: %s -> %s", sourceInst.Spec.Image, instance.Spec.Image))
	}

	if sourceTopo != targetTopo {
		if !bf.AllowTopologyChange {
			return reasonBootstrapBlocked, fmt.Sprintf(
				"topology transition %s from %s requires spec.bootstrapFrom.allowTopologyChange=true (FCM-3)",
				plan.topologyTransition, sourceInst.Name,
			)
		}
		plan.warnings = append(plan.warnings, "topology transition authorized: "+plan.topologyTransition)
	}

	tlsDowngrade := sourceInst.Spec.TLSSecretName != "" && instance.Spec.TLSSecretName == ""
	authDowngrade := sourceInst.Spec.UsersSecretName != "" && instance.Spec.UsersSecretName == ""
	if tlsDowngrade || authDowngrade {
		if !bf.AllowSecurityDowngrade {
			return reasonBootstrapBlocked, fmt.Sprintf(
				"target omits TLS or auth Secrets active on source %s; match security posture or set spec.bootstrapFrom.allowSecurityDowngrade=true (FCM-3)",
				sourceInst.Name,
			)
		}
		plan.warnings = append(plan.warnings, "security posture downgrade explicitly authorized via allowSecurityDowngrade=true")
	}

	return "", ""
}

func (r *TerzoReconciler) resolveBackupPVCBootstrap(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	bf *databasev1alpha1.TerzoBootstrapFromSpec,
	plan *resolvedBootstrapPlan,
) (string, string, error) {
	if strings.TrimSpace(bf.BackupName) == "" {
		return reasonInvalidBootstrapSpec, "spec.bootstrapFrom.backupName is required when transferPath=backup-pvc (FCM-4)", nil
	}
	if plan.alreadyMaterialize && instance.Status.Bootstrap != nil &&
		instance.Status.Bootstrap.MaterializedBackupPVC != "" &&
		instance.Status.Bootstrap.MaterializedArtifactPath != "" {
		plan.backupPVCName = instance.Status.Bootstrap.MaterializedBackupPVC
		plan.backupArtifactPath = instance.Status.Bootstrap.MaterializedArtifactPath
		plan.sourceRef = instance.Status.Bootstrap.SourceRef
		return "", "", nil
	}

	bkp := &databasev1alpha1.TerzoBackup{}
	bkpKey := types.NamespacedName{Namespace: instance.Namespace, Name: bf.BackupName}
	if err := r.Get(ctx, bkpKey, bkp); err != nil {
		if apierrors.IsNotFound(err) {
			return reasonBootstrapBlocked, fmt.Sprintf("source TerzoBackup %s not found in namespace %s (FCM-4)", bf.BackupName, instance.Namespace), nil
		}
		return "", "", fmt.Errorf("read source TerzoBackup %s: %w", bf.BackupName, err)
	}
	if !bkp.DeletionTimestamp.IsZero() {
		return reasonBootstrapBlocked, fmt.Sprintf("source TerzoBackup %s is terminating", bf.BackupName), nil
	}
	if isDRBackup(bkp) || bkp.Spec.StorageClaimName == "" {
		return reasonInvalidBootstrapSpec,
			fmt.Sprintf("source TerzoBackup %s uses objectStore rather than a backup PVC; use transferPath=object-store-pitr instead (FCM-4)", bf.BackupName), nil
	}
	if bkp.Status.Phase != databasev1alpha1.TerzoBackupPhaseSucceeded || bkp.Status.ArtifactPath == "" {
		return reasonBootstrapBlocked, fmt.Sprintf("source TerzoBackup %s has not succeeded yet (phase=%s)", bf.BackupName, bkp.Status.Phase), nil
	}
	if plan.sourceInstanceName != "" && bkp.Spec.InstanceName != plan.sourceInstanceName {
		return reasonBootstrapBlocked, fmt.Sprintf(
			"source TerzoBackup %s belongs to instance %q, not declared sourceInstanceName %q (FCM-3)",
			bf.BackupName, bkp.Spec.InstanceName, plan.sourceInstanceName,
		), nil
	}

	plan.backupPVCName = bkp.Spec.StorageClaimName
	plan.backupArtifactPath = bkp.Status.ArtifactPath
	if plan.sourceInstanceName != "" {
		plan.sourceRef = fmt.Sprintf("terzo/%s@backup/%s", plan.sourceInstanceName, bkp.Name)
	} else {
		plan.sourceRef = fmt.Sprintf("backup/%s(%s)", bkp.Name, bkp.Spec.InstanceName)
	}
	return "", "", nil
}

func (r *TerzoReconciler) resolveObjectStoreBootstrap(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	bf *databasev1alpha1.TerzoBootstrapFromSpec,
	sourceInst *databasev1alpha1.Terzo,
	plan *resolvedBootstrapPlan,
) (string, string, error) {
	rp, targetArgs, err := parseBootstrapPITR(bf.PointInTime)
	if err != nil {
		return reasonInvalidBootstrapSpec, err.Error(), nil
	}
	var store *databasev1alpha1.TerzoObjectStoreSpec
	if bf.ArchiveStore != nil && strings.TrimSpace(bf.ArchiveStore.URL) != "" {
		store = bf.ArchiveStore
	} else if sourceInst != nil && hasArchiveBackup(sourceInst) {
		store = sourceInst.Spec.Backup.ArchiveStore
	}
	if store == nil {
		return reasonBootstrapBlocked,
			"transferPath=object-store-pitr requires spec.bootstrapFrom.archiveStore or a sourceInstanceName with spec.backup.archiveStore (FCM-4)", nil
	}
	if !plan.alreadyMaterialize && store.CredentialsSecretName != "" {
		sec := &corev1.Secret{}
		if getErr := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: store.CredentialsSecretName}, sec); getErr != nil {
			if apierrors.IsNotFound(getErr) {
				return reasonBootstrapBlocked, fmt.Sprintf("bootstrap archiveStore credentials Secret %s is missing", store.CredentialsSecretName), nil
			}
			return "", "", fmt.Errorf("read bootstrap archiveStore credentials Secret %s: %w", store.CredentialsSecretName, getErr)
		}
	}

	dbUpper := strings.ToUpper(strings.TrimSpace(bf.PointInTime.DatabaseName))
	plan.archiveStore = store
	plan.pitrDBUpper = dbUpper
	plan.pitrTargetArgs = targetArgs
	plan.pitrRecoveryPoint = rp
	plan.sourceRef = fmt.Sprintf("%s/%s@%s", strings.TrimRight(store.URL, "/"), dbUpper, rp)
	return "", "", nil
}

// appendBootstrapInitContainer attaches an idempotent, Restricted-PSA initContainer
// that materializes cloned/migrated data into /var/lib/terzo once before the main
// Terzo container starts (FCM-5). Works cleanly with WaitForFirstConsumer PVCs and zero extra RBAC.
func appendBootstrapInitContainer(
	instance *databasev1alpha1.Terzo,
	plan *resolvedBootstrapPlan,
	sts *appsv1.StatefulSet,
) {
	if plan == nil {
		return
	}
	nonRootUser := int64(65532)
	readOnlyRoot := true
	allowPrivilegeEscalation := false
	runAsNonRoot := true

	volumeMounts := []corev1.VolumeMount{
		{Name: dataVolumeName, MountPath: dataMountPath},
		{Name: tmpVolumeName, MountPath: tmpMountPath},
	}
	var envVars []corev1.EnvVar
	var envFrom []corev1.EnvFromSource
	var args []string

	if isHAEnabled(instance) {
		envVars = append(envVars, corev1.EnvVar{Name: "TERZO_BOOTSTRAP_ONLY_ORDINAL_ZERO", Value: "1"})
	}

	if plan.transferPath == databasev1alpha1.TerzoBootstrapTransferBackupPVC {
		sts.Spec.Template.Spec.Volumes = append(sts.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: bootstrapBackupVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: plan.backupPVCName,
					ReadOnly:  true,
				},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      bootstrapBackupVolumeName,
			MountPath: backupMountPath,
			ReadOnly:  true,
		})
		script := `set -eu
marker="` + bootstrapDoneSentinelPath + `"
if [ -f "$marker" ]; then
  exit 0
fi
if [ -n "${TERZO_BOOTSTRAP_ONLY_ORDINAL_ZERO:-}" ] && [ "${HOSTNAME%-0}" = "$HOSTNAME" ]; then
  exit 0
fi
tar --no-overwrite-dir --no-same-owner --no-same-permissions -m -xzf "$1" -C ` + dataMountPath + `
find ` + dataMountPath + ` -name 'data.redb' -size +0c | grep -q .
printf 'mode=%s path=backup-pvc artifact=%s\n' "$2" "$1" > "$marker"`
		args = []string{script, bootstrapInitContainerName, plan.backupArtifactPath, string(plan.mode)}
	} else {
		objEnv, objEnvFrom := objectStoreEnv(plan.archiveStore)
		envVars = append(envVars, objEnv...)
		envFrom = append(envFrom, objEnvFrom...)
		script := `set -eu
marker="` + bootstrapDoneSentinelPath + `"
if [ -f "$marker" ]; then
  exit 0
fi
if [ -n "${TERZO_BOOTSTRAP_ONLY_ORDINAL_ZERO:-}" ] && [ "${HOSTNAME%-0}" = "$HOSTNAME" ]; then
  exit 0
fi
store="$1"
db="$2"
mode="$3"
shift 3
/usr/local/bin/terzo restore-pitr --archive-store "$store" --db "$db" --target-dir ` + dataMountPath + ` "$@" --json
test -s "` + dataMountPath + `/$db/data.redb"
printf 'mode=%s path=object-store-pitr db=%s\n' "$mode" "$db" > "$marker"`
		args = make([]string, 0, 5+len(plan.pitrTargetArgs))
		args = append(args, script, bootstrapInitContainerName, plan.archiveStore.URL, plan.pitrDBUpper, string(plan.mode))
		args = append(args, plan.pitrTargetArgs...)
	}

	initContainer := corev1.Container{
		Name:            bootstrapInitContainerName,
		Image:           instance.Spec.Image,
		ImagePullPolicy: pullPolicy(instance),
		Command:         []string{shellBin, shellFlagEC},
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
	}
	sts.Spec.Template.Spec.InitContainers = append(sts.Spec.Template.Spec.InitContainers, initContainer)
}

func (r *TerzoReconciler) observeBootstrapPod(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
) (succeeded, failed bool, failMsg string) {
	pod := &corev1.Pod{}
	podKey := types.NamespacedName{Namespace: instance.Namespace, Name: instance.Name + "-0"}
	if err := r.Get(ctx, podKey, pod); err != nil {
		return false, false, ""
	}
	for _, st := range pod.Status.InitContainerStatuses {
		if st.Name != bootstrapInitContainerName {
			continue
		}
		if st.State.Terminated != nil {
			if st.State.Terminated.ExitCode == 0 {
				return true, false, ""
			}
			return false, true, fmt.Sprintf(
				"bootstrap initContainer %s exited with code %d (%s): %s",
				bootstrapInitContainerName, st.State.Terminated.ExitCode, st.State.Terminated.Reason, strings.TrimSpace(st.State.Terminated.Message),
			)
		}
		if st.LastTerminationState.Terminated != nil && st.LastTerminationState.Terminated.ExitCode != 0 {
			return false, true, fmt.Sprintf(
				"bootstrap initContainer %s failing with exit code %d (%s)",
				bootstrapInitContainerName, st.LastTerminationState.Terminated.ExitCode, st.LastTerminationState.Terminated.Reason,
			)
		}
	}
	return false, false, ""
}

func (r *TerzoReconciler) evaluateBootstrap(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	plan *resolvedBootstrapPlan,
	ready bool,
	now time.Time,
) (bootstrapEvaluation, error) {
	if plan == nil {
		return bootstrapEvaluation{}, nil
	}

	prev := instance.Status.Bootstrap
	podDone, podFailed, podFailMsg := r.observeBootstrapPod(ctx, instance)
	materialized := (prev != nil && prev.DataMaterialized) || podDone || ready

	limitations := []string{
		"Live zero-downtime streaming/CDC migration is not supported; materialization uses backup-pvc or object-store-pitr",
	}
	if plan.mode == databasev1alpha1.TerzoBootstrapModeMigration {
		limitations = append(limitations, "DNS/ingress and consumer Secret/endpoint cutover remains platform-managed")
	}

	st := &databasev1alpha1.TerzoBootstrapStatus{
		Mode:                  string(plan.mode),
		Posture:               string(plan.posture),
		TransferPath:          string(plan.transferPath),
		SourceRef:             plan.sourceRef,
		SourceImage:           plan.sourceImage,
		TargetImage:           plan.targetImage,
		TopologyTransition:    plan.topologyTransition,
		CompatibilityChecked:  true,
		CompatibilityWarnings: plan.warnings,
		DataMaterialized:      materialized,
		Limitations:           limitations,
	}
	if materialized && plan.transferPath == databasev1alpha1.TerzoBootstrapTransferBackupPVC {
		st.MaterializedBackupPVC = plan.backupPVCName
		st.MaterializedArtifactPath = plan.backupArtifactPath
	}

	eval := bootstrapEvaluation{status: st}

	switch {
	case !materialized && podFailed:
		st.Phase = databasev1alpha1.TerzoBootstrapPhaseFailed
		st.SourcePosture = bootstrapInitialSourcePosture(plan)
		st.RollbackPosture = "delete-failed-target-source-untouched"
		st.CutoverState = bootstrapInitialCutoverState(plan)
		st.Message = podFailMsg
		eval.ready = false
		eval.reason = reasonBootstrapFailed
		eval.message = podFailMsg
		eval.requeueAfter = requeueWorkloadDelay
	case !materialized:
		st.Phase = databasev1alpha1.TerzoBootstrapPhaseTransferring
		st.SourcePosture = bootstrapInitialSourcePosture(plan)
		st.RollbackPosture = rollbackDeleteTarget
		st.CutoverState = bootstrapInitialCutoverState(plan)
		st.Message = fmt.Sprintf("Materializing %s data via %s from %s", plan.mode, plan.transferPath, plan.sourceRef)
		eval.ready = false
		eval.reason = reasonBootstrapTransferring
		eval.message = st.Message
		eval.requeueAfter = requeueProgressDelay
	case !ready:
		st.Phase = databasev1alpha1.TerzoBootstrapPhaseVerifying
		st.SourcePosture = bootstrapInitialSourcePosture(plan)
		st.RollbackPosture = rollbackDeleteTarget
		st.CutoverState = bootstrapInitialCutoverState(plan)
		st.Message = fmt.Sprintf("Data materialized from %s; waiting for target Terzo workload readiness (FCM-6)", plan.sourceRef)
		eval.ready = false
		eval.reason = reasonBootstrapVerifying
		eval.message = st.Message
		eval.requeueAfter = requeueProgressDelay
	default:
		st.Verified = true
		if prev != nil && prev.CompletedAt != "" {
			st.CompletedAt = prev.CompletedAt
		} else {
			st.CompletedAt = now.UTC().Format(time.RFC3339)
		}
		if err := r.applyBootstrapPostVerificationState(ctx, instance, plan, st, &eval); err != nil {
			return eval, err
		}
	}

	r.emitBootstrapEvents(instance, eval)
	return eval, nil
}

func bootstrapInitialSourcePosture(plan *resolvedBootstrapPlan) string {
	if plan.sourceInstanceName == "" {
		return sourcePostureExternalArchive
	}
	return sourcePostureCoexistingActive
}

func bootstrapInitialCutoverState(plan *resolvedBootstrapPlan) string {
	if plan.mode != databasev1alpha1.TerzoBootstrapModeMigration {
		return cutoverStateNotApplicable
	}
	if plan.posture == databasev1alpha1.TerzoBootstrapPostureCutover {
		return cutoverStateAwaitingApproval
	}
	return cutoverStateSideBySideReady
}

func (r *TerzoReconciler) applyBootstrapPostVerificationState(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	plan *resolvedBootstrapPlan,
	st *databasev1alpha1.TerzoBootstrapStatus,
	eval *bootstrapEvaluation,
) error {
	if plan.mode != databasev1alpha1.TerzoBootstrapModeMigration {
		st.Phase = databasev1alpha1.TerzoBootstrapPhaseReady
		st.CutoverState = cutoverStateNotApplicable
		st.SourcePosture = bootstrapInitialSourcePosture(plan)
		st.RollbackPosture = rollbackDeleteTarget
		st.Message = fmt.Sprintf("%s target materialized via %s from %s and verified Ready", plan.mode, plan.transferPath, plan.sourceRef)
		eval.ready = true
		eval.reason = reasonBootstrapVerified
		eval.message = st.Message
		return nil
	}

	if plan.posture == databasev1alpha1.TerzoBootstrapPostureSideBySide {
		st.Phase = databasev1alpha1.TerzoBootstrapPhaseReady
		st.CutoverState = cutoverStateSideBySideReady
		st.SourcePosture = bootstrapInitialSourcePosture(plan)
		st.RollbackPosture = "keep-traffic-on-source-and-delete-target"
		st.Message = fmt.Sprintf("Side-by-side migration target materialized via %s from %s and verified Ready", plan.transferPath, plan.sourceRef)
		eval.ready = true
		eval.reason = reasonBootstrapVerified
		eval.message = st.Message
		return nil
	}

	// Migration with cutover posture (FCM-7 / FCM-8).
	if !instance.Spec.BootstrapFrom.CutoverApproved {
		st.Phase = databasev1alpha1.TerzoBootstrapPhaseReady
		st.CutoverState = cutoverStateAwaitingApproval
		st.SourcePosture = bootstrapInitialSourcePosture(plan)
		st.RollbackPosture = "revert-client-routing-to-retained-source"
		st.Message = fmt.Sprintf(
			"Migration target verified Ready from %s; set spec.bootstrapFrom.cutoverApproved=true after switching clients to complete cutover (FCM-7)",
			plan.sourceRef,
		)
		eval.ready = true
		eval.reason = reasonBootstrapVerified
		eval.message = st.Message
		return nil
	}

	st.Phase = databasev1alpha1.TerzoBootstrapPhaseCutoverComplete
	st.CutoverState = cutoverStateCompleted
	if plan.sourceRetention == databasev1alpha1.TerzoBootstrapSourceSuspendOnCutover && plan.sourceInstanceName != "" {
		if err := r.suspendMigrationSource(ctx, instance, plan.sourceInstanceName); err != nil {
			return err
		}
		st.SourcePosture = sourcePostureSuspendedOnCutover
		st.RollbackPosture = "unsuspend-source-and-revert-client-routing"
		st.Message = fmt.Sprintf(
			"Migration cutover completed; source Terzo %s suspended with durable PVC retained for rollback (FCM-7/FCM-8)",
			plan.sourceInstanceName,
		)
	} else {
		st.SourcePosture = sourcePostureRetainedActive
		if plan.sourceInstanceName == "" {
			st.SourcePosture = sourcePostureExternalArchive
		}
		st.RollbackPosture = "revert-client-routing-to-retained-source"
		st.Message = fmt.Sprintf("Migration cutover completed from %s; source retained untouched for rollback (FCM-7/FCM-8)", plan.sourceRef)
	}
	eval.ready = true
	eval.reason = reasonBootstrapCutoverDone
	eval.message = st.Message
	return nil
}

func (r *TerzoReconciler) suspendMigrationSource(
	ctx context.Context,
	target *databasev1alpha1.Terzo,
	sourceName string,
) error {
	src := &databasev1alpha1.Terzo{}
	srcKey := types.NamespacedName{Namespace: target.Namespace, Name: sourceName}
	if err := r.Get(ctx, srcKey, src); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read migration source %s for cutover suspend: %w", sourceName, err)
	}
	if src.Spec.Suspended {
		return nil
	}
	src.Spec.Suspended = true
	if err := r.Update(ctx, src); err != nil {
		return fmt.Errorf("suspend migration source %s during approved cutover: %w", sourceName, err)
	}
	logf.FromContext(ctx).WithValues("terzo", clientKey(target), "source", sourceName).Info("suspended migration source after cutover approval")
	return nil
}

func (r *TerzoReconciler) emitBootstrapEvents(instance *databasev1alpha1.Terzo, eval bootstrapEvaluation) {
	if eval.status == nil {
		return
	}
	prevPhase := ""
	if instance.Status.Bootstrap != nil {
		prevPhase = string(instance.Status.Bootstrap.Phase)
	}
	curPhase := string(eval.status.Phase)
	if curPhase == prevPhase {
		return
	}
	switch eval.status.Phase {
	case databasev1alpha1.TerzoBootstrapPhaseTransferring:
		r.event(instance, corev1.EventTypeNormal, reasonBootstrapTransferring, eval.message)
	case databasev1alpha1.TerzoBootstrapPhaseReady:
		r.event(instance, corev1.EventTypeNormal, reasonBootstrapVerified, eval.message)
	case databasev1alpha1.TerzoBootstrapPhaseCutoverComplete:
		r.event(instance, corev1.EventTypeNormal, reasonBootstrapCutoverDone, eval.message)
	case databasev1alpha1.TerzoBootstrapPhaseFailed:
		r.event(instance, corev1.EventTypeWarning, reasonBootstrapFailed, eval.message)
	}
}

func setBootstrapCondition(conditions *[]metav1.Condition, eval bootstrapEvaluation, generation int64) {
	if eval.status == nil {
		return
	}
	st := metav1.ConditionFalse
	if eval.ready {
		st = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:               databasev1alpha1.ConditionBootstrapReady,
		Status:             st,
		Reason:             eval.reason,
		Message:            eval.message,
		ObservedGeneration: generation,
	})
}

func (r *TerzoReconciler) blockBootstrap(
	ctx context.Context,
	key types.NamespacedName,
	instance *databasev1alpha1.Terzo,
	reason, message string,
) (ctrl.Result, error) {
	res, err := r.blockPrerequisiteWithReason(ctx, key, instance, reason, message)
	if err != nil {
		return ctrl.Result{}, err
	}
	bf := instance.Spec.BootstrapFrom
	if bf != nil {
		_ = r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
			status.Bootstrap = &databasev1alpha1.TerzoBootstrapStatus{
				Phase:                databasev1alpha1.TerzoBootstrapPhaseValidating,
				Mode:                 string(bf.Mode),
				Posture:              string(effectiveBootstrapPosture(bf)),
				TransferPath:         string(bf.TransferPath),
				TargetImage:          instance.Spec.Image,
				CompatibilityChecked: false,
				Message:              message,
				Limitations: []string{
					"Live zero-downtime streaming/CDC migration is not supported; materialization uses backup-pvc or object-store-pitr",
				},
			}
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type:               databasev1alpha1.ConditionBootstrapReady,
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            message,
				ObservedGeneration: instance.Generation,
			})
		})
	}
	return *res, nil
}
