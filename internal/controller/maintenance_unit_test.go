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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	testMaintScheduleSun3AM = "0 3 * * 0"
	testMaintBerlinTZ       = "Europe/Berlin"
)

func testUnitMaintenanceWindowEvalAndValidation(t *testing.T) {
	// MWM-8: disabled/nil defaults transparently to unrestricted development default.
	evalDefault, err := evaluateMaintenanceWindow(nil, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
	mustNoErr(t, err)
	if evalDefault.enabled || !evalDefault.windowOpen || evalDefault.effectiveSchedule != defaultUnrestrictedSchedule {
		t.Fatalf("unexpected default eval: %+v", evalDefault)
	}

	spec := &databasev1alpha1.TerzoMaintenanceWindowSpec{
		Enabled:         true,
		Schedule:        testMaintScheduleSun3AM,
		DurationMinutes: 60,
		TimeZone:        testMaintBerlinTZ,
	}

	// MWM-2 / MWM-10: Winter CET (+01:00) -> Sunday 03:00 Berlin == 02:00 UTC.
	sunWinterBefore := time.Date(2026, 12, 6, 1, 59, 0, 0, time.UTC)
	evClosed, err := evaluateMaintenanceWindow(spec, sunWinterBefore)
	mustNoErr(t, err)
	if evClosed.windowOpen || evClosed.nextWindowStart == nil || !evClosed.nextWindowStart.Equal(&metav1.Time{Time: time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC)}) {
		t.Fatalf("expected closed before CET window, got %+v", evClosed)
	}

	sunWinterOpen := time.Date(2026, 12, 6, 2, 30, 0, 0, time.UTC)
	evOpen, err := evaluateMaintenanceWindow(spec, sunWinterOpen)
	mustNoErr(t, err)
	if !evOpen.windowOpen || evOpen.currentWindowEnd == nil || !evOpen.currentWindowEnd.Time.Equal(time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected open during CET window, got %+v", evOpen)
	}

	sunWinterAfter := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	evAfter, err := evaluateMaintenanceWindow(spec, sunWinterAfter)
	mustNoErr(t, err)
	if evAfter.windowOpen {
		t.Fatalf("expected closed exactly at window end, got %+v", evAfter)
	}

	// DST Summer CEST (+02:00) -> Sunday 03:00 Berlin == 01:00 UTC.
	sunSummerOpen := time.Date(2026, 7, 5, 1, 15, 0, 0, time.UTC)
	evSummer, err := evaluateMaintenanceWindow(spec, sunSummerOpen)
	mustNoErr(t, err)
	if !evSummer.windowOpen || !evSummer.currentWindowEnd.Time.Equal(time.Date(2026, 7, 5, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected open during CEST window, got %+v", evSummer)
	}

	// Validation rejections (MWM-1 / MWM-5 / MWM-10).
	for _, bad := range []*databasev1alpha1.TerzoMaintenanceWindowSpec{
		{Enabled: true, TimeZone: defaultTimeZone},
		{Enabled: true, Schedule: testMaintScheduleSun3AM},
		{Enabled: true, Schedule: testMaintScheduleSun3AM, TimeZone: "Invalid/Zone"},
		{Enabled: true, Schedule: testMaintScheduleSun3AM, TimeZone: defaultTimeZone, DurationMinutes: 2},
		{Enabled: true, Schedule: "bad cron", TimeZone: defaultTimeZone},
		{Enabled: true, Schedule: testMaintScheduleSun3AM, TimeZone: defaultTimeZone, Override: &databasev1alpha1.TerzoMaintenanceOverrideSpec{Class: "invalid", Reason: "r", Actor: "a"}},
		{Enabled: true, Schedule: testMaintScheduleSun3AM, TimeZone: defaultTimeZone, Override: &databasev1alpha1.TerzoMaintenanceOverrideSpec{Class: databasev1alpha1.TerzoMaintenanceOverrideSecurity, Actor: "a"}},
	} {
		if err := validateMaintenanceWindowSpec(bad); err == nil {
			t.Fatalf("expected validation error for %+v", bad)
		}
	}
}

func makeUnitTestSelfSignedCertPEM(t *testing.T, notBefore, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	mustNoErr(t, err)
	tpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mwm-unit.default.svc"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tpl, &tpl, &key.PublicKey, key)
	mustNoErr(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func testUnitMaintenanceWindowDeferralAndOverrides(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(100)

	// Start on Thursday 2026-12-03 10:00 UTC (window Sunday 03:00 Berlin = 02:00 UTC is CLOSED).
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Now:      func() time.Time { return now },
	}

	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mwm-tls", Namespace: unitNamespace, UID: "tls-uid-1"},
		Data: map[string][]byte{
			corev1.TLSCertKey:       makeUnitTestSelfSignedCertPEM(t, now.Add(-time.Hour), now.Add(90*24*time.Hour)),
			corev1.TLSPrivateKeyKey: []byte("dummy-key"),
		},
	}
	mustNoErr(t, cl.Create(ctx, tlsSecret))

	key := types.NamespacedName{Name: "mwm-unit", Namespace: unitNamespace}
	inst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:         unitTerzoImage,
			TLSSecretName: tlsSecret.Name,
			MaintenanceWindow: &databasev1alpha1.TerzoMaintenanceWindowSpec{
				Enabled:         true,
				Schedule:        testMaintScheduleSun3AM,
				DurationMinutes: 60,
				TimeZone:        testMaintBerlinTZ,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, inst))

	// Initial creation proceeds immediately even though maintenance window is closed.
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	sts.Status.CurrentRevision = unitRev1
	sts.Status.UpdateRevision = unitRev1
	mustNoErr(t, cl.Status().Update(ctx, sts))

	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, key, inst))
	if inst.Status.Phase != databasev1alpha1.TerzoPhaseReady || inst.Status.MaintenanceWindow == nil || inst.Status.MaintenanceWindow.WindowOpen {
		t.Fatalf("expected Ready with closed maintenance window, got phase=%s mw=%+v", inst.Status.Phase, inst.Status.MaintenanceWindow)
	}

	// MWM-3 / MWM-6: disruptive image + resource update outside window is DEFERRED (StatefulSet untouched).
	inst.Generation = 2
	inst.Spec.Image = "ghcr.io/fischerjulian/terzo:v2"
	inst.Spec.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}
	mustNoErr(t, cl.Update(ctx, inst))

	res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected RequeueAfter targeting next window open, got %v", res.RequeueAfter)
	}
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Template.Spec.Containers[0].Image != unitTerzoImage {
		t.Fatalf("deferred image upgrade leaked into StatefulSet: got %s, want %s", sts.Spec.Template.Spec.Containers[0].Image, unitTerzoImage)
	}
	mustNoErr(t, cl.Get(ctx, key, inst))
	if inst.Status.EffectiveImage != unitTerzoImage || len(inst.Status.MaintenanceWindow.PendingOperations) != 2 {
		t.Fatalf("expected 2 deferred ops on v1, got effective=%s ops=%+v", inst.Status.EffectiveImage, inst.Status.MaintenanceWindow.PendingOperations)
	}
	if c := apimeta.FindStatusCondition(inst.Status.Conditions, databasev1alpha1.ConditionMaintenanceDeferred); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("expected MaintenanceDeferred=True, got %+v", c)
	}

	// MWM-4 / MWM-5: explicit security-override dispatches immediately and records audit trail (deduplicated).
	inst.Generation = 3
	inst.Spec.MaintenanceWindow.Override = &databasev1alpha1.TerzoMaintenanceOverrideSpec{
		Class:      databasev1alpha1.TerzoMaintenanceOverrideSecurity,
		Reason:     "CVE-2026-11111 KEV",
		Actor:      "secops",
		Generation: 3,
	}
	mustNoErr(t, cl.Update(ctx, inst))

	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Template.Spec.Containers[0].Image != "ghcr.io/fischerjulian/terzo:v2" {
		t.Fatalf("security-override failed to update StatefulSet image: got %s", sts.Spec.Template.Spec.Containers[0].Image)
	}
	mustNoErr(t, cl.Get(ctx, key, inst))
	if len(inst.Status.MaintenanceWindow.PendingOperations) != 0 || len(inst.Status.MaintenanceWindow.OverrideAuditTrail) != 1 {
		t.Fatalf("expected empty pending ops and 1 audit record, got %+v", inst.Status.MaintenanceWindow)
	}
	if inst.Status.MaintenanceWindow.OverrideAuditTrail[0].Reason != "CVE-2026-11111 KEV" {
		t.Fatalf("unexpected audit trail record: %+v", inst.Status.MaintenanceWindow.OverrideAuditTrail[0])
	}

	// Mark v2 converged.
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.CurrentRevision = unitRev2
	sts.Status.UpdateRevision = unitRev2
	mustNoErr(t, cl.Status().Update(ctx, sts))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)

	// MWM-4: TLS certificate expiring within 7d triggers automatic security-override on rotation.
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: tlsSecret.Name, Namespace: unitNamespace}, tlsSecret))
	tlsSecret.Data[corev1.TLSCertKey] = makeUnitTestSelfSignedCertPEM(t, now.Add(-time.Hour), now.Add(48*time.Hour))
	mustNoErr(t, cl.Update(ctx, tlsSecret))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, key, inst))
	if len(inst.Status.MaintenanceWindow.OverrideAuditTrail) != 2 ||
		inst.Status.MaintenanceWindow.OverrideAuditTrail[0].Actor != fieldOwner {
		t.Fatalf("expected automatic expiring-cert security-override audit record, got %+v", inst.Status.MaintenanceWindow.OverrideAuditTrail)
	}

	// Routine long-lived cert rotation (90d validity) stays deferred while window is closed, then MWM-9 window change dispatches it.
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: tlsSecret.Name, Namespace: unitNamespace}, tlsSecret))
	tlsSecret.Data[corev1.TLSCertKey] = makeUnitTestSelfSignedCertPEM(t, now.Add(-time.Hour), now.Add(90*24*time.Hour))
	mustNoErr(t, cl.Update(ctx, tlsSecret))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, key, inst))
	if len(inst.Status.MaintenanceWindow.PendingOperations) != 1 || inst.Status.MaintenanceWindow.PendingOperations[0].Class != opClassSecretRotation {
		t.Fatalf("expected routine 90d cert rotation to be deferred, got %+v", inst.Status.MaintenanceWindow.PendingOperations)
	}

	// MWM-9: move maintenance window to cover `now` (Thursday 10:00 UTC) -> deferred op dispatches automatically!
	inst.Generation = 4
	inst.Spec.MaintenanceWindow.Schedule = "0 10 * * 4"
	inst.Spec.MaintenanceWindow.TimeZone = defaultTimeZone
	mustNoErr(t, cl.Update(ctx, inst))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, key, inst))
	if !inst.Status.MaintenanceWindow.WindowOpen || len(inst.Status.MaintenanceWindow.PendingOperations) != 0 {
		t.Fatalf("MWM-9 window re-evaluation failed to open and dispatch: %+v", inst.Status.MaintenanceWindow)
	}

	// MWM-7: TerzoBackupSchedule defers scheduled backups while maintenance window is open (10:00..11:00 UTC) and runs once closed!
	schedNow := time.Date(2026, 12, 3, 10, 5, 5, 0, time.UTC)
	schedRec := &TerzoBackupScheduleReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Now:      func() time.Time { return schedNow },
	}
	schedKey := types.NamespacedName{Name: "mwm-coord-sched", Namespace: unitNamespace}
	mustNoErr(t, cl.Create(ctx, &databasev1alpha1.TerzoBackupSchedule{
		ObjectMeta: metav1.ObjectMeta{Name: schedKey.Name, Namespace: unitNamespace, CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 3, 10, 0, 10, 0, time.UTC))},
		Spec: databasev1alpha1.TerzoBackupScheduleSpec{
			InstanceName:   key.Name,
			Schedule:       testCronEvery5Min,
			TimeZone:       defaultTimeZone,
			BackupTemplate: databasev1alpha1.TerzoBackupTemplateSpec{StorageClaimName: unitBackupPVCName},
		},
	}))
	_, err = schedRec.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	schedObj := &databasev1alpha1.TerzoBackupSchedule{}
	mustNoErr(t, cl.Get(ctx, schedKey, schedObj))
	if schedObj.Status.TotalScheduled != 0 {
		t.Fatalf("MWM-7: scheduled backup must defer during open maintenance window, got TotalScheduled=%d", schedObj.Status.TotalScheduled)
	}
	if deg := apimeta.FindStatusCondition(schedObj.Status.Conditions, databasev1alpha1.ConditionDegraded); deg == nil || deg.Reason != reasonMaintenanceWindowActive {
		t.Fatalf("expected MaintenanceWindowActive condition, got %+v", deg)
	}

	// Advance clock past maintenance window end (11:00:05 UTC) -> scheduled backup now executes cleanly!
	schedNow = time.Date(2026, 12, 3, 11, 0, 5, 0, time.UTC)
	_, err = schedRec.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, schedObj))
	if schedObj.Status.TotalScheduled != 1 {
		t.Fatalf("MWM-7: expected scheduled backup to run once maintenance window closed, got TotalScheduled=%d", schedObj.Status.TotalScheduled)
	}

	evts := drainEvents(recorder)
	for _, want := range []string{"MaintenanceOperationDeferred", "MaintenanceWindowOverridden", "ScheduledBackupDeferredByMaintenance"} {
		if countEventsContaining(evts, want) == 0 {
			t.Fatalf("expected event %q in %v", want, evts)
		}
	}
}
