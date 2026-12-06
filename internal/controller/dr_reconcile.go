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
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	reasonDRDisabled            = "DRDisabled"
	reasonDRReady               = "DRReady"
	reasonDRPrerequisiteMissing = "DRPrerequisiteMissing"
	reasonDRRPOBreached         = "DRRPOBreached"
	reasonDRDrillOverdue        = "DRDrillOverdue"
	reasonDRFailoverRunning     = "DRFailoverRunning"
	reasonDRFailoverSucceeded   = "DRFailoverSucceeded"
	reasonDRFailoverFailed      = "DRFailoverFailed"
	reasonInvalidDRSpec         = "InvalidDisasterRecoverySpec"

	drDrillNotDrilled = "not-drilled"
	drDrillCurrent    = "current"
	drDrillOverdue    = "overdue"
	drDrillFailed     = "failed"

	apiVersionBatchV1         = "batch/v1"
	kindJob                   = "Job"
	defaultDRRTOSeconds int64 = 1800
)

type drFailoverObservation struct {
	phase           databasev1alpha1.TerzoDRFailoverPhase
	jobName         string
	message         string
	observedRTOSecs *int64
	completedAt     string
	requeueAfter    time.Duration
}

type drEvaluation struct {
	status       *databasev1alpha1.TerzoDisasterRecoveryStatus
	drReady      bool
	drReason     string
	drMessage    string
	rpoHealthy   bool
	rpoReason    string
	rpoMessage   string
	requeueAfter time.Duration
}

func isDREnabled(instance *databasev1alpha1.Terzo) bool {
	return instance.Spec.DisasterRecovery != nil && instance.Spec.DisasterRecovery.Enabled
}

func drEmergencySecretNames(instance *databasev1alpha1.Terzo) []string {
	if !isDREnabled(instance) {
		return nil
	}
	dr := instance.Spec.DisasterRecovery
	out := make([]string, 0, len(dr.EmergencySecretNames)+1)
	for _, s := range dr.EmergencySecretNames {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if dr.Failover != nil && dr.Failover.ArchiveStore != nil && dr.Failover.ArchiveStore.CredentialsSecretName != "" {
		if !slices.Contains(out, dr.Failover.ArchiveStore.CredentialsSecretName) {
			out = append(out, dr.Failover.ArchiveStore.CredentialsSecretName)
		}
	}
	return out
}

func defaultDRRPOSeconds(posture databasev1alpha1.TerzoDRPosture) int64 {
	switch posture {
	case databasev1alpha1.TerzoDRPostureHotStandby:
		return 60
	case databasev1alpha1.TerzoDRPostureWarmStandby, databasev1alpha1.TerzoDRPosturePilotLight:
		return 300
	default:
		return 3600
	}
}

func effectiveDRPosture(dr *databasev1alpha1.TerzoDisasterRecoverySpec) databasev1alpha1.TerzoDRPosture {
	if dr == nil || dr.Posture == "" {
		return databasev1alpha1.TerzoDRPostureBackupAndRestore
	}
	return dr.Posture
}

func effectiveDRScope(dr *databasev1alpha1.TerzoDisasterRecoverySpec) databasev1alpha1.TerzoDRScope {
	if dr == nil || dr.DisasterScope == "" {
		return databasev1alpha1.TerzoDRScopeClusterLoss
	}
	return dr.DisasterScope
}

func effectiveDRCadence(dr *databasev1alpha1.TerzoDisasterRecoverySpec) databasev1alpha1.TerzoDRDrillCadence {
	if dr == nil || dr.DrillCadence == "" {
		return databasev1alpha1.TerzoDRDrillCadenceQuarterly
	}
	return dr.DrillCadence
}

func drillCadenceDuration(c databasev1alpha1.TerzoDRDrillCadence) time.Duration {
	switch c {
	case databasev1alpha1.TerzoDRDrillCadenceMonthly:
		return 30 * 24 * time.Hour
	case databasev1alpha1.TerzoDRDrillCadenceQuarterly:
		return 90 * 24 * time.Hour
	case databasev1alpha1.TerzoDRDrillCadenceAnnually:
		return 365 * 24 * time.Hour
	default:
		return 0
	}
}

func resolveDRArchiveStore(instance *databasev1alpha1.Terzo) *databasev1alpha1.TerzoObjectStoreSpec {
	if isDREnabled(instance) && instance.Spec.DisasterRecovery.Failover != nil &&
		instance.Spec.DisasterRecovery.Failover.ArchiveStore != nil &&
		strings.TrimSpace(instance.Spec.DisasterRecovery.Failover.ArchiveStore.URL) != "" {
		return instance.Spec.DisasterRecovery.Failover.ArchiveStore
	}
	if hasArchiveBackup(instance) {
		return instance.Spec.Backup.ArchiveStore
	}
	return nil
}

// validateDisasterRecoverySpec validates structural DR intent before workload apply (DR-1, DR-2, DR-8).
func validateDisasterRecoverySpec(instance *databasev1alpha1.Terzo) error {
	if !isDREnabled(instance) {
		return nil
	}
	dr := instance.Spec.DisasterRecovery
	scope := effectiveDRScope(dr)
	if scope == databasev1alpha1.TerzoDRScopeSiteLoss || scope == databasev1alpha1.TerzoDRScopeRegionLoss {
		if strings.TrimSpace(dr.SiteName) == "" {
			return fmt.Errorf("spec.disasterRecovery.siteName is required for disasterScope %q (DR-1/DR-2)", scope)
		}
		if strings.TrimSpace(dr.SecondarySiteName) == "" {
			return fmt.Errorf("spec.disasterRecovery.secondarySiteName is required for disasterScope %q (DR-2)", scope)
		}
		if strings.EqualFold(strings.TrimSpace(dr.SiteName), strings.TrimSpace(dr.SecondarySiteName)) {
			return fmt.Errorf("spec.disasterRecovery.secondarySiteName must differ from siteName %q (DR-2)", dr.SiteName)
		}
	}
	if dr.LastDrill != nil {
		if _, err := time.Parse(time.RFC3339, dr.LastDrill.DrilledAt); err != nil {
			return fmt.Errorf("spec.disasterRecovery.lastDrill.drilledAt %q must be RFC 3339: %w", dr.LastDrill.DrilledAt, err)
		}
	}
	if dr.Failover != nil && dr.Failover.Mode != "" && dr.Failover.Mode != databasev1alpha1.TerzoDRFailoverModeNone {
		if _, _, err := parseDRFailoverTarget(dr.Failover); err != nil {
			return err
		}
	}
	return nil
}

func parseDRFailoverTarget(f *databasev1alpha1.TerzoDRFailoverSpec) (string, []string, error) {
	if strings.TrimSpace(f.TargetDatabase) == "" {
		return "", nil, fmt.Errorf("spec.disasterRecovery.failover.targetDatabase is required when failover.mode=%q", f.Mode)
	}
	modes := 0
	if f.TargetTime != "" {
		modes++
	}
	if f.TargetLSN != nil {
		modes++
	}
	if f.TargetLatest {
		modes++
	}
	if modes != 1 {
		return "", nil, fmt.Errorf("spec.disasterRecovery.failover must set exactly one of targetTime, targetLsn, or targetLatest")
	}
	if f.TargetTime != "" {
		if _, err := time.Parse(time.RFC3339Nano, f.TargetTime); err != nil {
			return "", nil, fmt.Errorf("spec.disasterRecovery.failover.targetTime %q is not valid RFC 3339: %w", f.TargetTime, err)
		}
		return "time=" + f.TargetTime, []string{flagTargetTime, f.TargetTime}, nil
	}
	if f.TargetLSN != nil {
		if *f.TargetLSN < 1 {
			return "", nil, fmt.Errorf("spec.disasterRecovery.failover.targetLsn must be >= 1")
		}
		lsn := strconv.FormatInt(*f.TargetLSN, 10)
		return "lsn=" + lsn, []string{flagTargetLSN, lsn}, nil
	}
	return recoveryPointLatest, []string{flagTargetLatest}, nil
}

func drFailoverJobName(instance *databasev1alpha1.Terzo) string {
	mode := "dr"
	if instance.Spec.DisasterRecovery != nil && instance.Spec.DisasterRecovery.Failover != nil {
		mode = string(instance.Spec.DisasterRecovery.Failover.Mode)
	}
	return fmt.Sprintf("%s-dr-%s-g%d", instance.Name, mode, instance.Generation)
}

func labelsForDRJob(instance *databasev1alpha1.Terzo, mode databasev1alpha1.TerzoDRFailoverMode) map[string]string {
	labels := labelsFor(instance)
	labels["database.terzo.io/component"] = "dr-" + string(mode)
	return labels
}

func desiredDRFailoverJob(
	instance *databasev1alpha1.Terzo,
	mode databasev1alpha1.TerzoDRFailoverMode,
	archiveStore *databasev1alpha1.TerzoObjectStoreSpec,
	dbUpper string,
	targetArgs []string,
) *batchv1.Job {
	jobName := drFailoverJobName(instance)
	labels := labelsForDRJob(instance, mode)

	if mode == databasev1alpha1.TerzoDRFailoverModeRehearsal {
		// Non-disruptive rehearsal: restore into ephemeral /tmp/dr-rehearsal without
		// ever mounting or mutating the live instance data PVC (DR-8).
		nonRootUser := int64(65532)
		readOnlyRoot := true
		allowPrivilegeEscalation := false
		runAsNonRoot := true
		automountToken := false
		backoffLimit := int32(1)
		envVars, envFrom := objectStoreEnv(archiveStore)

		script := `set -eu
store="$1"
db="$2"
shift 2
mkdir -p /tmp/dr-rehearsal
/usr/local/bin/terzo restore-pitr --archive-store "$store" --db "$db" --target-dir /tmp/dr-rehearsal "$@" --json
test -s "/tmp/dr-rehearsal/$db/data.redb"`
		cmdArgs := make([]string, 0, 5+len(targetArgs))
		cmdArgs = append(cmdArgs, script, "terzo-dr-rehearsal", archiveStore.URL, dbUpper)
		cmdArgs = append(cmdArgs, targetArgs...)

		return &batchv1.Job{
			TypeMeta:   metav1.TypeMeta{APIVersion: apiVersionBatchV1, Kind: kindJob},
			ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: instance.Namespace, Labels: labels},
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
							Name:            "dr-rehearsal",
							Image:           instance.Spec.Image,
							ImagePullPolicy: pullPolicy(instance),
							Command:         []string{shellBin, shellFlagEC},
							Args:            cmdArgs,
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
							VolumeMounts: []corev1.VolumeMount{
								{Name: tmpVolumeName, MountPath: tmpMountPath},
							},
						}},
						Volumes: []corev1.Volume{
							{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						},
					},
				},
			},
		}
	}

	// Cutover recovery: reconstruct suspended target instance's data PVC directly (DR-5 / DR-6).
	args := make([]string, 0, 8+len(targetArgs))
	args = append(args,
		"restore-pitr",
		flagArchiveStore, archiveStore.URL,
		"--db", dbUpper,
		"--target-dir", dataMountPath,
	)
	args = append(args, targetArgs...)
	args = append(args, "--json")

	return buildRestrictedObjectStoreJob(
		jobName,
		instance.Namespace,
		labels,
		instance,
		"dr-cutover",
		[]string{"/usr/local/bin/terzo"},
		args,
		instance.Name,
		false,
		archiveStore,
	)
}

func (r *TerzoReconciler) reconcileDRFailover(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	now time.Time,
) (drFailoverObservation, error) {
	obs := drFailoverObservation{phase: databasev1alpha1.TerzoDRFailoverPhaseIdle}
	if !isDREnabled(instance) {
		return obs, nil
	}
	f := instance.Spec.DisasterRecovery.Failover
	if f == nil || f.Mode == "" || f.Mode == databasev1alpha1.TerzoDRFailoverModeNone {
		return obs, nil
	}

	archiveStore := resolveDRArchiveStore(instance)
	if archiveStore == nil {
		obs.phase = databasev1alpha1.TerzoDRFailoverPhaseFailed
		obs.message = "DR failover requires an off-cluster archive store (spec.backup.archiveStore or spec.disasterRecovery.failover.archiveStore)"
		return obs, nil
	}
	if f.Mode == databasev1alpha1.TerzoDRFailoverModeCutover && !instance.Spec.Suspended {
		obs.phase = databasev1alpha1.TerzoDRFailoverPhaseValidating
		obs.message = fmt.Sprintf("DR cutover requires target Terzo instance %s to be suspended (spec.suspended=true) before reconstructing data PVC (DR-4/DR-5)", instance.Name)
		return obs, nil
	}
	recoveryPoint, targetArgs, err := parseDRFailoverTarget(f)
	if err != nil {
		obs.phase = databasev1alpha1.TerzoDRFailoverPhaseFailed
		obs.message = err.Error()
		return obs, nil
	}

	dbUpper := strings.ToUpper(strings.TrimSpace(f.TargetDatabase))
	jobName := drFailoverJobName(instance)
	obs.jobName = jobName
	jobKey := types.NamespacedName{Namespace: instance.Namespace, Name: jobName}
	job := &batchv1.Job{}
	if err := r.Get(ctx, jobKey, job); err != nil {
		if !apierrors.IsNotFound(err) {
			return obs, fmt.Errorf("get DR %s Job %s: %w", f.Mode, jobKey, err)
		}
		job = desiredDRFailoverJob(instance, f.Mode, archiveStore, dbUpper, targetArgs)
		if err := controllerutil.SetControllerReference(instance, job, r.Scheme); err != nil {
			return obs, fmt.Errorf("set owner reference on DR Job: %w", err)
		}
		if err := r.Create(ctx, job); err != nil {
			r.event(instance, corev1.EventTypeWarning, "DRJobCreateFailed", err.Error())
			return obs, fmt.Errorf("create DR %s Job %s: %w", f.Mode, jobKey, err)
		}
		logf.FromContext(ctx).WithValues("terzo", clientKey(instance)).Info("started DR Job", "mode", f.Mode, "job", jobName, "target", recoveryPoint)
	}

	if job.Status.Succeeded > 0 {
		var rtoSecs int64
		if job.Status.StartTime != nil && job.Status.CompletionTime != nil {
			d := max(int64(job.Status.CompletionTime.Sub(job.Status.StartTime.Time).Seconds()), 0)
			rtoSecs = d
		} else if job.Status.StartTime != nil {
			d := max(int64(now.Sub(job.Status.StartTime.Time).Seconds()), 0)
			rtoSecs = d
		}
		obs.observedRTOSecs = &rtoSecs
		if job.Status.CompletionTime != nil {
			obs.completedAt = job.Status.CompletionTime.UTC().Format(time.RFC3339)
		} else {
			obs.completedAt = now.UTC().Format(time.RFC3339)
		}
		if f.Mode == databasev1alpha1.TerzoDRFailoverModeRehearsal {
			obs.phase = databasev1alpha1.TerzoDRFailoverPhaseVerified
			obs.message = fmt.Sprintf("DR rehearsal Job %s verified %s@%s from %s in %ds", jobName, dbUpper, recoveryPoint, archiveStore.URL, rtoSecs)
		} else {
			obs.phase = databasev1alpha1.TerzoDRFailoverPhaseCutoverReady
			obs.message = fmt.Sprintf("DR cutover Job %s reconstructed %s@%s from %s in %ds; unsuspend instance to resume service", jobName, dbUpper, recoveryPoint, archiveStore.URL, rtoSecs)
		}
		return obs, nil
	}

	if job.Status.Failed > 0 {
		obs.phase = databasev1alpha1.TerzoDRFailoverPhaseFailed
		obs.message = fmt.Sprintf("DR %s Job %s failed for %s@%s; inspect Job pod logs, verify archive credentials and target point, then update spec.disasterRecovery.failover to retry (DR-9)", f.Mode, jobName, dbUpper, recoveryPoint)
		return obs, nil
	}

	obs.phase = databasev1alpha1.TerzoDRFailoverPhaseExecuting
	obs.message = fmt.Sprintf("DR %s Job %s is running for %s@%s", f.Mode, jobName, dbUpper, recoveryPoint)
	obs.requeueAfter = requeueProgressDelay
	return obs, nil
}

func clientKey(instance *databasev1alpha1.Terzo) types.NamespacedName {
	return types.NamespacedName{Namespace: instance.Namespace, Name: instance.Name}
}

func (r *TerzoReconciler) verifyEmergencySecrets(ctx context.Context, instance *databasev1alpha1.Terzo) []string {
	var missing []string
	seen := make(map[string]bool)
	checkSecret := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		sec := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: name}, sec); err != nil {
			missing = append(missing, name)
			return
		}
		hasData := false
		for _, v := range sec.Data {
			if len(v) > 0 {
				hasData = true
				break
			}
		}
		if !hasData {
			missing = append(missing, name+"(empty)")
		}
	}
	if store := resolveDRArchiveStore(instance); store != nil {
		checkSecret(store.CredentialsSecretName)
	}
	for _, s := range drEmergencySecretNames(instance) {
		checkSecret(s)
	}
	slices.Sort(missing)
	return missing
}

func (r *TerzoReconciler) evaluateDisasterRecovery(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	archive *databasev1alpha1.TerzoArchiveStatus,
	failover drFailoverObservation,
	now time.Time,
) drEvaluation {
	if !isDREnabled(instance) {
		return drEvaluation{
			status: &databasev1alpha1.TerzoDisasterRecoveryStatus{
				Enabled:          false,
				EffectivePosture: "disabled",
				FailoverPhase:    databasev1alpha1.TerzoDRFailoverPhaseIdle,
			},
			drReady:    false,
			drReason:   reasonDRDisabled,
			drMessage:  "Disaster recovery posture is not enabled on this instance",
			rpoHealthy: true,
			rpoReason:  reasonDRDisabled,
			rpoMessage: "Disaster recovery RPO monitoring is disabled",
		}
	}

	dr := instance.Spec.DisasterRecovery
	posture := effectiveDRPosture(dr)
	scope := effectiveDRScope(dr)
	cadence := effectiveDRCadence(dr)
	targetRPO := defaultDRRPOSeconds(posture)
	if dr.TargetRPOSeconds != nil {
		targetRPO = *dr.TargetRPOSeconds
	}
	targetRTO := defaultDRRTOSeconds
	if dr.TargetRTOSeconds != nil {
		targetRTO = *dr.TargetRTOSeconds
	}

	archiveStore := resolveDRArchiveStore(instance)
	archiveURL := ""
	if archiveStore != nil {
		archiveURL = archiveStore.URL
	}
	missingSecrets := r.verifyEmergencySecrets(ctx, instance)
	emergencyOK := len(missingSecrets) == 0 && archiveURL != ""

	var observedRPO *int64
	if archive != nil && archive.LatestRecoverableTime != "" {
		if latest, err := time.Parse(time.RFC3339, archive.LatestRecoverableTime); err == nil {
			lag := max(int64(now.Sub(latest).Seconds()), 0)
			observedRPO = &lag
		}
	}

	var observedRTO *int64
	if failover.observedRTOSecs != nil {
		v := *failover.observedRTOSecs
		observedRTO = &v
	} else if dr.LastDrill != nil && dr.LastDrill.MeasuredRTOSeconds != nil {
		v := *dr.LastDrill.MeasuredRTOSeconds
		observedRTO = &v
	}

	drillStatus, lastDrillAt, nextDrillDueAt := evaluateDRDrillStatus(dr, failover, cadence, now)
	residualRisks := collectDRResidualRisks(posture, scope, archiveURL, missingSecrets, observedRPO, targetRPO, observedRTO, targetRTO, drillStatus, failover)

	status := &databasev1alpha1.TerzoDisasterRecoveryStatus{
		Enabled:                 true,
		EffectivePosture:        string(posture),
		DisasterScope:           string(scope),
		SiteName:                dr.SiteName,
		SecondarySiteName:       dr.SecondarySiteName,
		ArchiveStoreURL:         archiveURL,
		EmergencyInputsVerified: emergencyOK,
		MissingEmergencyInputs:  missingSecrets,
		TargetRPOSeconds:        targetRPO,
		ObservedRPOSeconds:      observedRPO,
		TargetRTOSeconds:        targetRTO,
		ObservedRTOSeconds:      observedRTO,
		DrillStatus:             drillStatus,
		LastDrillAt:             lastDrillAt,
		NextDrillDueAt:          nextDrillDueAt,
		FailoverPhase:           failover.phase,
		FailoverJobName:         failover.jobName,
		LastFailoverMessage:     failover.message,
		ResidualRisks:           residualRisks,
	}

	eval := drEvaluation{
		status:       status,
		requeueAfter: failover.requeueAfter,
	}

	// RPO health check (DR-7)
	switch {
	case archiveURL == "":
		eval.rpoHealthy = false
		eval.rpoReason = reasonDRPrerequisiteMissing
		eval.rpoMessage = "No off-cluster archive store configured for DR RPO tracking"
	case observedRPO != nil && *observedRPO > targetRPO:
		eval.rpoHealthy = false
		eval.rpoReason = reasonDRRPOBreached
		eval.rpoMessage = fmt.Sprintf("Observed archive RPO lag %ds exceeds targetRPOSeconds %ds", *observedRPO, targetRPO)
	case observedRPO != nil:
		eval.rpoHealthy = true
		eval.rpoReason = reasonDRReady
		eval.rpoMessage = fmt.Sprintf("Observed archive RPO lag %ds is within targetRPOSeconds %ds", *observedRPO, targetRPO)
	default:
		eval.rpoHealthy = true
		eval.rpoReason = reasonDRReady
		eval.rpoMessage = fmt.Sprintf("Off-cluster archive store %s configured; awaiting first archived WAL timestamp (target RPO %ds)", archiveURL, targetRPO)
	}

	// Overall DR readiness check (DR-1..DR-9)
	switch {
	case archiveURL == "":
		eval.drReady = false
		eval.drReason = reasonDRPrerequisiteMissing
		eval.drMessage = "DR requires an off-cluster archive store (spec.backup.archiveStore or spec.disasterRecovery.failover.archiveStore)"
	case len(missingSecrets) > 0:
		eval.drReady = false
		eval.drReason = reasonDRPrerequisiteMissing
		eval.drMessage = fmt.Sprintf("Missing or empty emergency recovery Secrets: %s", strings.Join(missingSecrets, ", "))
	case failover.phase == databasev1alpha1.TerzoDRFailoverPhaseFailed:
		eval.drReady = false
		eval.drReason = reasonDRFailoverFailed
		eval.drMessage = failover.message
	case failover.phase == databasev1alpha1.TerzoDRFailoverPhaseValidating || failover.phase == databasev1alpha1.TerzoDRFailoverPhaseExecuting:
		eval.drReady = false
		eval.drReason = reasonDRFailoverRunning
		eval.drMessage = failover.message
	case !eval.rpoHealthy:
		eval.drReady = false
		eval.drReason = reasonDRRPOBreached
		eval.drMessage = eval.rpoMessage
	case drillStatus == drDrillOverdue || drillStatus == drDrillFailed:
		eval.drReady = false
		eval.drReason = reasonDRDrillOverdue
		eval.drMessage = fmt.Sprintf("DR drill posture is %s (cadence=%s, nextDue=%s)", drillStatus, cadence, nextDrillDueAt)
	default:
		eval.drReady = true
		eval.drReason = reasonDRReady
		eval.drMessage = fmt.Sprintf("DR posture %s (%s) ready against %s (target RPO=%ds, RTO=%ds, drill=%s)",
			posture, scope, archiveURL, targetRPO, targetRTO, drillStatus)
	}

	r.emitDREvents(instance, eval)
	return eval
}

func evaluateDRDrillStatus(
	dr *databasev1alpha1.TerzoDisasterRecoverySpec,
	failover drFailoverObservation,
	cadence databasev1alpha1.TerzoDRDrillCadence,
	now time.Time,
) (status, lastDrillAt, nextDueAt string) {
	if failover.phase == databasev1alpha1.TerzoDRFailoverPhaseFailed {
		return drDrillFailed, "", ""
	}

	var latest time.Time
	var latestOutcome string
	if dr.LastDrill != nil {
		if parsed, err := time.Parse(time.RFC3339, dr.LastDrill.DrilledAt); err == nil {
			latest = parsed.UTC()
			latestOutcome = dr.LastDrill.Outcome
		}
	}
	if (failover.phase == databasev1alpha1.TerzoDRFailoverPhaseVerified || failover.phase == databasev1alpha1.TerzoDRFailoverPhaseCutoverReady) && failover.completedAt != "" {
		if parsed, err := time.Parse(time.RFC3339, failover.completedAt); err == nil {
			if latest.IsZero() || !parsed.Before(latest) {
				latest = parsed.UTC()
				latestOutcome = "passed"
			}
		}
	}

	if latest.IsZero() {
		return drDrillNotDrilled, "", ""
	}
	lastDrillAt = latest.Format(time.RFC3339)
	if latestOutcome == drDrillFailed {
		return drDrillFailed, lastDrillAt, ""
	}
	if d := drillCadenceDuration(cadence); d > 0 {
		due := latest.Add(d)
		nextDueAt = due.Format(time.RFC3339)
		if now.After(due) {
			return drDrillOverdue, lastDrillAt, nextDueAt
		}
	}
	return drDrillCurrent, lastDrillAt, nextDueAt
}

func collectDRResidualRisks(
	posture databasev1alpha1.TerzoDRPosture,
	scope databasev1alpha1.TerzoDRScope,
	archiveURL string,
	missingSecrets []string,
	observedRPO *int64,
	targetRPO int64,
	observedRTO *int64,
	targetRTO int64,
	drillStatus string,
	failover drFailoverObservation,
) []string {
	var risks []string
	if archiveURL == "" {
		risks = append(risks, "No off-cluster archive store configured; catastrophe recovery cannot proceed")
	}
	if len(missingSecrets) > 0 {
		risks = append(risks, "Emergency recovery Secrets missing: "+strings.Join(missingSecrets, ", "))
	}
	switch drillStatus {
	case drDrillNotDrilled:
		risks = append(risks, "No DR rehearsal or exercise recorded yet; RTO/RPO posture is unverified")
	case drDrillOverdue:
		risks = append(risks, "Latest DR rehearsal is past declared drillCadence")
	case drDrillFailed:
		risks = append(risks, "Latest DR rehearsal or cutover failed and requires remediation")
	}
	if observedRPO != nil && *observedRPO > targetRPO {
		risks = append(risks, fmt.Sprintf("Live archive RPO lag (%ds) exceeds target (%ds)", *observedRPO, targetRPO))
	}
	if observedRTO != nil && *observedRTO > targetRTO {
		risks = append(risks, fmt.Sprintf("Observed recovery RTO (%ds) exceeds target (%ds)", *observedRTO, targetRTO))
	}
	if posture == databasev1alpha1.TerzoDRPostureBackupAndRestore || posture == databasev1alpha1.TerzoDRPosturePilotLight {
		risks = append(risks, "DNS/ingress consumer cutover to the recovered site remains platform-managed")
	}
	if scope == databasev1alpha1.TerzoDRScopeSiteLoss || scope == databasev1alpha1.TerzoDRScopeRegionLoss {
		risks = append(risks, "Cross-site object-store bucket replication durability depends on external storage configuration")
	}
	if failover.phase == databasev1alpha1.TerzoDRFailoverPhaseCutoverReady {
		risks = append(risks, "Cutover data reconstructed while suspended; operator must unsuspend instance and switch client routing")
	}
	return risks
}

func (r *TerzoReconciler) emitDREvents(instance *databasev1alpha1.Terzo, eval drEvaluation) {
	prevDR := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionDisasterRecoveryReady)
	wantStatus := metav1.ConditionFalse
	eventType := corev1.EventTypeWarning
	if eval.drReady {
		wantStatus = metav1.ConditionTrue
		eventType = corev1.EventTypeNormal
	}
	if prevDR == nil || prevDR.Status != wantStatus || prevDR.Reason != eval.drReason {
		r.event(instance, eventType, eval.drReason, eval.drMessage)
	}

	prevFailover := ""
	if instance.Status.DisasterRecovery != nil {
		prevFailover = string(instance.Status.DisasterRecovery.FailoverPhase)
	}
	curFailover := string(eval.status.FailoverPhase)
	if curFailover != prevFailover {
		switch eval.status.FailoverPhase {
		case databasev1alpha1.TerzoDRFailoverPhaseVerified, databasev1alpha1.TerzoDRFailoverPhaseCutoverReady:
			r.event(instance, corev1.EventTypeNormal, reasonDRFailoverSucceeded, eval.status.LastFailoverMessage)
		case databasev1alpha1.TerzoDRFailoverPhaseFailed:
			r.event(instance, corev1.EventTypeWarning, reasonDRFailoverFailed, eval.status.LastFailoverMessage)
		}
	}
}

func setDRConditions(conditions *[]metav1.Condition, eval drEvaluation, generation int64) {
	drStatus := metav1.ConditionFalse
	if eval.drReady {
		drStatus = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:               databasev1alpha1.ConditionDisasterRecoveryReady,
		Status:             drStatus,
		Reason:             eval.drReason,
		Message:            eval.drMessage,
		ObservedGeneration: generation,
	})
	rpoStatus := metav1.ConditionFalse
	if eval.rpoHealthy {
		rpoStatus = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:               databasev1alpha1.ConditionRPOHealthy,
		Status:             rpoStatus,
		Reason:             eval.rpoReason,
		Message:            eval.rpoMessage,
		ObservedGeneration: generation,
	})
}
