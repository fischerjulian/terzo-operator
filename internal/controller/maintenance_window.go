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
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	defaultMaintenanceDurationMins int32 = 60
	defaultUnrestrictedSchedule          = "unrestricted (development default)"
	maintenanceRoutingRespecting         = "window-respecting"
	maxOverrideAuditEntries              = 10
	tlsCertExpiryOverrideWindow          = 7 * 24 * time.Hour

	opClassImageUpgrade        = "image-upgrade"
	opClassResourceChange      = "resource-change"
	opClassSecretRotation      = "secret-rotation"
	opClassTLSCertRotation     = "tls-certificate-rotation"
	opClassConfigurationChange = "configuration-change"

	reasonInvalidMaintenanceWindow      = "InvalidMaintenanceWindow"
	reasonMaintenanceWindowOpen         = "MaintenanceWindowOpen"
	reasonMaintenanceWindowClosed       = "MaintenanceWindowClosed"
	reasonMaintenanceWindowUnrestricted = "MaintenanceWindowUnrestricted"
	reasonDeferredToMaintenanceWindow   = "DeferredToMaintenanceWindow"
	reasonNoDeferredOperations          = "NoDeferredOperations"
	reasonMaintenanceWindowActive       = "MaintenanceWindowActive"
)

type maintenanceWindowEval struct {
	enabled           bool
	effectiveSchedule string
	effectiveTimeZone string
	durationMinutes   int32
	windowOpen        bool
	currentWindowEnd  *metav1.Time
	nextWindowStart   *metav1.Time
	nextWindowEnd     *metav1.Time
}

type maintenanceDecision struct {
	eval          maintenanceWindowEval
	deferred      bool
	pendingOps    []databasev1alpha1.TerzoDeferredOperation
	appliedRecord *databasev1alpha1.TerzoMaintenanceOverrideRecord
	runningImage  string
}

func validateMaintenanceWindowSpec(spec *databasev1alpha1.TerzoMaintenanceWindowSpec) error {
	if spec == nil || !spec.Enabled {
		return nil
	}
	if strings.TrimSpace(spec.Schedule) == "" {
		return fmt.Errorf("spec.maintenanceWindow.schedule is required when enabled is true")
	}
	if strings.TrimSpace(spec.TimeZone) == "" {
		return fmt.Errorf("spec.maintenanceWindow.timeZone must be explicitly set when enabled is true (MWM-10)")
	}
	if spec.DurationMinutes != 0 && (spec.DurationMinutes < 5 || spec.DurationMinutes > 1440) {
		return fmt.Errorf("spec.maintenanceWindow.durationMinutes must be between 5 and 1440")
	}
	if _, err := parseCronSchedule(spec.Schedule, spec.TimeZone); err != nil {
		return fmt.Errorf("invalid spec.maintenanceWindow: %w", err)
	}
	if spec.Override != nil {
		if spec.Override.Class != databasev1alpha1.TerzoMaintenanceOverrideSecurity &&
			spec.Override.Class != databasev1alpha1.TerzoMaintenanceOverrideEmergency {
			return fmt.Errorf("invalid spec.maintenanceWindow.override.class %q", spec.Override.Class)
		}
		if strings.TrimSpace(spec.Override.Reason) == "" || strings.TrimSpace(spec.Override.Actor) == "" {
			return fmt.Errorf("spec.maintenanceWindow.override requires non-empty reason and actor (MWM-5)")
		}
	}
	return nil
}

func effectiveMaintenanceDuration(spec *databasev1alpha1.TerzoMaintenanceWindowSpec) (int32, time.Duration) {
	mins := defaultMaintenanceDurationMins
	if spec != nil && spec.DurationMinutes > 0 {
		mins = spec.DurationMinutes
	}
	return mins, time.Duration(mins) * time.Minute
}

func blockScheduledBackupsDuringMaintenance(spec *databasev1alpha1.TerzoMaintenanceWindowSpec) bool {
	if spec == nil || !spec.Enabled {
		return false
	}
	if spec.BlockScheduledBackups == nil {
		return true
	}
	return *spec.BlockScheduledBackups
}

// evaluateMaintenanceWindow computes whether `now` falls inside an open
// maintenance window and calculates the next window boundaries in the declared
// IANA timezone (MWM-2 / MWM-8 / MWM-10).
func evaluateMaintenanceWindow(spec *databasev1alpha1.TerzoMaintenanceWindowSpec, now time.Time) (maintenanceWindowEval, error) {
	if spec == nil || !spec.Enabled {
		return maintenanceWindowEval{
			enabled:           false,
			effectiveSchedule: defaultUnrestrictedSchedule,
			effectiveTimeZone: defaultTimeZone,
			windowOpen:        true,
		}, nil
	}
	if err := validateMaintenanceWindowSpec(spec); err != nil {
		return maintenanceWindowEval{}, err
	}

	tz := strings.TrimSpace(spec.TimeZone)
	mins, dur := effectiveMaintenanceDuration(spec)
	parsed, err := parseCronSchedule(spec.Schedule, tz)
	if err != nil {
		return maintenanceWindowEval{}, err
	}

	nowUTC := now.UTC()
	lookback := nowUTC.Add(-dur - time.Minute)
	lastStart, count := parsed.collectDueWindows(lookback, nowUTC)

	eval := maintenanceWindowEval{
		enabled:           true,
		effectiveSchedule: strings.TrimSpace(spec.Schedule),
		effectiveTimeZone: tz,
		durationMinutes:   mins,
	}

	if count > 0 && nowUTC.Before(lastStart.Add(dur)) {
		eval.windowOpen = true
		curEnd := metav1.NewTime(lastStart.Add(dur))
		eval.currentWindowEnd = &curEnd
		nextStart, ok := parsed.Next(nowUTC)
		if ok && !nextStart.After(curEnd.Time) {
			nextStart, ok = parsed.Next(curEnd.Add(-time.Minute))
		}
		if ok {
			ns := metav1.NewTime(nextStart)
			ne := metav1.NewTime(nextStart.Add(dur))
			eval.nextWindowStart = &ns
			eval.nextWindowEnd = &ne
		}
		return eval, nil
	}

	eval.windowOpen = false
	if nextStart, ok := parsed.Next(nowUTC); ok {
		ns := metav1.NewTime(nextStart)
		ne := metav1.NewTime(nextStart.Add(dur))
		eval.nextWindowStart = &ns
		eval.nextWindowEnd = &ne
	}
	return eval, nil
}

// detectDisruptiveOperations compares an existing live StatefulSet against the
// desired StatefulSet to classify pending disruptive rollouts (MWM-3 / MWM-6).
func detectDisruptiveOperations(
	existingSts, desiredSts *appsv1.StatefulSet,
	prevStatus *databasev1alpha1.TerzoMaintenanceWindowStatus,
	now time.Time,
) []databasev1alpha1.TerzoDeferredOperation {
	if existingSts == nil || desiredSts == nil ||
		len(existingSts.Spec.Template.Spec.Containers) == 0 ||
		len(desiredSts.Spec.Template.Spec.Containers) == 0 {
		return nil
	}

	existingC := existingSts.Spec.Template.Spec.Containers[0]
	desiredC := desiredSts.Spec.Template.Spec.Containers[0]

	waitingMap := make(map[string]metav1.Time)
	if prevStatus != nil {
		for _, op := range prevStatus.PendingOperations {
			waitingMap[op.Class] = op.WaitingSince
		}
	}
	waitSince := func(class string) metav1.Time {
		if prev, ok := waitingMap[class]; ok && !prev.IsZero() {
			return prev
		}
		return metav1.NewTime(now.UTC())
	}

	var ops []databasev1alpha1.TerzoDeferredOperation
	if existingC.Image != desiredC.Image {
		ops = append(ops, databasev1alpha1.TerzoDeferredOperation{
			Class:        opClassImageUpgrade,
			Summary:      fmt.Sprintf("image %s -> %s", existingC.Image, desiredC.Image),
			Routing:      maintenanceRoutingRespecting,
			WaitingSince: waitSince(opClassImageUpgrade),
		})
	}
	if !resourceRequirementsEqual(existingC.Resources, desiredC.Resources) {
		ops = append(ops, databasev1alpha1.TerzoDeferredOperation{
			Class:        opClassResourceChange,
			Summary:      "container CPU/memory requests or limits changed",
			Routing:      maintenanceRoutingRespecting,
			WaitingSince: waitSince(opClassResourceChange),
		})
	}
	existingHash := existingSts.Spec.Template.Annotations[secretHashAnnotation]
	desiredHash := desiredSts.Spec.Template.Annotations[secretHashAnnotation]
	if existingHash != desiredHash {
		ops = append(ops, databasev1alpha1.TerzoDeferredOperation{
			Class:        opClassSecretRotation,
			Summary:      "referenced authentication or TLS Secret metadata changed",
			Routing:      maintenanceRoutingRespecting,
			WaitingSince: waitSince(opClassSecretRotation),
		})
	}
	if !slices.Equal(existingC.Args, desiredC.Args) ||
		!containerPortsEqual(existingC.Ports, desiredC.Ports) ||
		!replicasPointerEqual(existingSts.Spec.Replicas, desiredSts.Spec.Replicas) {
		ops = append(ops, databasev1alpha1.TerzoDeferredOperation{
			Class:        opClassConfigurationChange,
			Summary:      "workload arguments, ports, or replica topology changed",
			Routing:      maintenanceRoutingRespecting,
			WaitingSince: waitSince(opClassConfigurationChange),
		})
	}
	return ops
}

func resourceRequirementsEqual(a, b corev1.ResourceRequirements) bool {
	return resourceListEqual(a.Requests, b.Requests) && resourceListEqual(a.Limits, b.Limits)
}

func resourceListEqual(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for k, qa := range a {
		qb, ok := b[k]
		if !ok || qa.Cmp(qb) != 0 {
			return false
		}
	}
	return true
}

func containerPortsEqual(a, b []corev1.ContainerPort) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].ContainerPort != b[i].ContainerPort || a[i].Protocol != b[i].Protocol {
			return false
		}
	}
	return true
}

func replicasPointerEqual(a, b *int32) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// tlsCertExpiringSoon inspects the X.509 NotAfter field of spec.tlsSecretName
// without ever logging certificate bytes so approaching-expiry certificate
// rotations can automatically route as security-override (MWM-4).
func tlsCertExpiringSoon(
	ctx context.Context,
	cl client.Client,
	instance *databasev1alpha1.Terzo,
	now time.Time,
) (bool, time.Time) {
	if instance.Spec.TLSSecretName == "" {
		return false, time.Time{}
	}
	secret := &corev1.Secret{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: instance.Spec.TLSSecretName}, secret); err != nil {
		return false, time.Time{}
	}
	block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
	if block == nil {
		return false, time.Time{}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false, time.Time{}
	}
	if cert.NotAfter.Sub(now.UTC()) <= tlsCertExpiryOverrideWindow {
		return true, cert.NotAfter.UTC()
	}
	return false, cert.NotAfter.UTC()
}

// evaluateMaintenanceOverride checks whether an explicit operator override or
// automatic expiring-certificate security-override authorizes bypassing a
// closed maintenance window (MWM-4 / MWM-5).
func evaluateMaintenanceOverride(
	ctx context.Context,
	cl client.Client,
	instance *databasev1alpha1.Terzo,
	secretHash string,
	pendingOps []databasev1alpha1.TerzoDeferredOperation,
	now time.Time,
) *databasev1alpha1.TerzoMaintenanceOverrideRecord {
	opNames := make([]string, 0, len(pendingOps))
	hasSecretRotation := false
	for _, op := range pendingOps {
		opNames = append(opNames, op.Class)
		if op.Class == opClassSecretRotation {
			hasSecretRotation = true
		}
	}

	// 1) Explicit spec.maintenanceWindow.override authorization.
	// A generation-scoped override is one-shot per spec generation so a previously
	// consumed override cannot silently bypass later secret rotations at the same generation.
	if instance.Spec.MaintenanceWindow != nil && instance.Spec.MaintenanceWindow.Override != nil {
		ov := instance.Spec.MaintenanceWindow.Override
		genMatch := ov.Generation > 0 &&
			ov.Generation >= instance.Generation &&
			!overrideGenerationAlreadyApplied(instance.Status.MaintenanceWindow, instance.Generation)
		hashMatch := ov.SecretHash != "" && ov.SecretHash == secretHash
		if genMatch || hashMatch {
			return &databasev1alpha1.TerzoMaintenanceOverrideRecord{
				AppliedAt:  metav1.NewTime(now.UTC()),
				Generation: instance.Generation,
				Class:      string(ov.Class),
				Reason:     ov.Reason,
				Actor:      ov.Actor,
				Operations: opNames,
			}
		}
	}

	// 2) Automatic security-override for TLS certificates expiring within 7 days (MWM-4).
	if hasSecretRotation && len(pendingOps) == 1 {
		if expiring, notAfter := tlsCertExpiringSoon(ctx, cl, instance, now); expiring {
			return &databasev1alpha1.TerzoMaintenanceOverrideRecord{
				AppliedAt:  metav1.NewTime(now.UTC()),
				Generation: instance.Generation,
				Class:      string(databasev1alpha1.TerzoMaintenanceOverrideSecurity),
				Reason:     fmt.Sprintf("TLS certificate expires within 7d (%s)", notAfter.Format(time.RFC3339)),
				Actor:      fieldOwner,
				Operations: []string{opClassTLSCertRotation},
			}
		}
	}

	return nil
}

func overrideGenerationAlreadyApplied(
	status *databasev1alpha1.TerzoMaintenanceWindowStatus,
	generation int64,
) bool {
	if status == nil {
		return false
	}
	for _, prev := range status.OverrideAuditTrail {
		if prev.Generation == generation && prev.Actor != fieldOwner {
			return true
		}
	}
	return false
}

func appendOverrideAuditRecord(
	existing []databasev1alpha1.TerzoMaintenanceOverrideRecord,
	rec *databasev1alpha1.TerzoMaintenanceOverrideRecord,
) []databasev1alpha1.TerzoMaintenanceOverrideRecord {
	if rec == nil {
		return existing
	}
	for _, prev := range existing {
		if prev.Generation == rec.Generation &&
			prev.Class == rec.Class &&
			prev.Reason == rec.Reason &&
			prev.Actor == rec.Actor &&
			slices.Equal(prev.Operations, rec.Operations) {
			return existing
		}
	}
	out := make([]databasev1alpha1.TerzoMaintenanceOverrideRecord, 0, min(len(existing)+1, maxOverrideAuditEntries))
	out = append(out, *rec)
	for i := 0; i < len(existing) && len(out) < maxOverrideAuditEntries; i++ {
		out = append(out, existing[i])
	}
	return out
}

func buildMaintenanceWindowStatus(
	prev *databasev1alpha1.TerzoMaintenanceWindowStatus,
	dec maintenanceDecision,
) *databasev1alpha1.TerzoMaintenanceWindowStatus {
	var audit []databasev1alpha1.TerzoMaintenanceOverrideRecord
	if prev != nil {
		audit = append([]databasev1alpha1.TerzoMaintenanceOverrideRecord(nil), prev.OverrideAuditTrail...)
	}
	if dec.appliedRecord != nil {
		audit = appendOverrideAuditRecord(audit, dec.appliedRecord)
	}
	return &databasev1alpha1.TerzoMaintenanceWindowStatus{
		Enabled:            dec.eval.enabled,
		EffectiveSchedule:  dec.eval.effectiveSchedule,
		EffectiveTimeZone:  dec.eval.effectiveTimeZone,
		DurationMinutes:    dec.eval.durationMinutes,
		WindowOpen:         dec.eval.windowOpen,
		CurrentWindowEnd:   dec.eval.currentWindowEnd.DeepCopy(),
		NextWindowStart:    dec.eval.nextWindowStart.DeepCopy(),
		NextWindowEnd:      dec.eval.nextWindowEnd.DeepCopy(),
		PendingOperations:  dec.pendingOps,
		OverrideAuditTrail: audit,
	}
}

func formatDeferredSummary(ops []databasev1alpha1.TerzoDeferredOperation) string {
	parts := make([]string, 0, len(ops))
	for _, op := range ops {
		parts = append(parts, fmt.Sprintf("%s (%s)", op.Class, op.Summary))
	}
	return strings.Join(parts, "; ")
}

func maintenanceWakeupDelay(dec maintenanceDecision, now time.Time) time.Duration {
	if !dec.eval.enabled {
		return 0
	}
	if dec.deferred && dec.eval.nextWindowStart != nil {
		d := dec.eval.nextWindowStart.Sub(now.UTC()) + time.Second
		if d < time.Second {
			return time.Second
		}
		return d
	}
	if dec.eval.windowOpen && dec.eval.currentWindowEnd != nil {
		d := dec.eval.currentWindowEnd.Sub(now.UTC()) + time.Second
		if d < time.Second {
			return time.Second
		}
		return d
	}
	return 0
}
