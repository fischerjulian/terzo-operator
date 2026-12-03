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
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const testCronEvery5Min = "*/5 * * * *"

func testUnitCronScheduleParser(t *testing.T) {
	ref := time.Date(2026, 12, 3, 10, 2, 15, 0, time.UTC)

	sched5m, err := parseCronSchedule(testCronEvery5Min, defaultTimeZone)
	mustNoErr(t, err)
	next, ok := sched5m.Next(ref)
	if !ok || !next.Equal(time.Date(2026, 12, 3, 10, 5, 0, 0, time.UTC)) {
		t.Fatalf("*/5 next = %v (ok=%v), want 10:05 UTC", next, ok)
	}
	if got := sched5m.estimatedCadence(ref); got != 5*time.Minute {
		t.Fatalf("estimatedCadence = %v, want 5m", got)
	}

	for _, tc := range []struct {
		expr string
		tz   string
		ref  time.Time
		want time.Time
	}{
		{"@hourly", "", ref, time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)},
		{"@daily", defaultTimeZone, ref, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)},
		{"@weekly", defaultTimeZone, ref, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)},
		{"@monthly", defaultTimeZone, ref, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"15,45 9-17/2 * * 1-5", defaultTimeZone, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 11, 15, 0, 0, time.UTC)},
		{"0 2 * * *", "Europe/Berlin", time.Date(2026, 12, 3, 0, 30, 0, 0, time.UTC), time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)},
		{"0 2 * * *", "Europe/Berlin", time.Date(2026, 7, 3, 0, 30, 0, 0, time.UTC), time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC)},
		{"0 0 * * 7", defaultTimeZone, ref, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)},
		{"0 0 15 * 1", defaultTimeZone, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)},
		{"5/20 * * * *", defaultTimeZone, time.Date(2026, 12, 3, 10, 6, 0, 0, time.UTC), time.Date(2026, 12, 3, 10, 25, 0, 0, time.UTC)},
	} {
		s, parseErr := parseCronSchedule(tc.expr, tc.tz)
		if parseErr != nil {
			t.Fatalf("parseCronSchedule(%q, %q) failed: %v", tc.expr, tc.tz, parseErr)
		}
		got, found := s.Next(tc.ref)
		if !found || !got.Equal(tc.want) {
			t.Fatalf("Next(%q, %q, %v) = %v (found=%v), want %v", tc.expr, tc.tz, tc.ref, got, found, tc.want)
		}
	}

	for _, bad := range []struct{ expr, tz string }{
		{"", defaultTimeZone},
		{"* * *", defaultTimeZone},
		{"* * * * * *", defaultTimeZone},
		{"*/0 * * * *", defaultTimeZone},
		{"60 * * * *", defaultTimeZone},
		{"0 24 * * *", defaultTimeZone},
		{"0 0 32 * *", defaultTimeZone},
		{"0 0 * 13 *", defaultTimeZone},
		{"0 0 * * 8", defaultTimeZone},
		{"10-5 * * * *", defaultTimeZone},
		{"1-2-3 * * * *", defaultTimeZone},
		{"1/2/3 * * * *", defaultTimeZone},
		{", * * * *", defaultTimeZone},
		{"abc * * * *", defaultTimeZone},
		{"0 0 31 2 *", defaultTimeZone},
		{testCronEvery5Min, "Mars/Olympus_Mons"},
	} {
		if _, parseErr := parseCronSchedule(bad.expr, bad.tz); parseErr == nil {
			t.Fatalf("expected parseCronSchedule(%q, %q) to fail", bad.expr, bad.tz)
		}
	}

	latest, cnt := sched5m.collectDueWindows(
		time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 3, 10, 17, 0, 0, time.UTC),
	)
	if cnt != 3 || !latest.Equal(time.Date(2026, 12, 3, 10, 15, 0, 0, time.UTC)) {
		t.Fatalf("collectDueWindows short = (%v, %d), want (10:15, 3)", latest, cnt)
	}

	sched1m, err := parseCronSchedule("*/1 * * * *", defaultTimeZone)
	mustNoErr(t, err)
	longLatest, longCnt := sched1m.collectDueWindows(
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 12, 34, 20, 0, time.UTC),
	)
	if longCnt < 1000 || !longLatest.Equal(time.Date(2026, 12, 10, 12, 34, 0, 0, time.UTC)) {
		t.Fatalf("collectDueWindows long outage = (%v, %d), want (2026-12-10 12:34, >=1000)", longLatest, longCnt)
	}

	longName := strings.Repeat("schedule-", 7) + "prod"
	bName := scheduledBackupName(longName, time.Date(2026, 12, 3, 14, 5, 0, 0, time.UTC))
	if len(bName) > 63 || !strings.HasSuffix(bName, "-20261203-1405") {
		t.Fatalf("long scheduledBackupName = %q (len=%d)", bName, len(bName))
	}
	if bName != scheduledBackupName(longName, time.Date(2026, 12, 3, 14, 5, 0, 0, time.UTC)) {
		t.Fatal("scheduledBackupName must be deterministic")
	}
}

func newTestBackupScheduleFixture(
	t *testing.T,
	name string,
	now *time.Time,
) (client.Client, *events.FakeRecorder, *TerzoBackupScheduleReconciler, types.NamespacedName) {
	t.Helper()
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(100)
	reconciler := &TerzoBackupScheduleReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Now:      func() time.Time { return *now },
	}
	inst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: unitBackupInstanceName, Namespace: unitNamespace},
		Spec:       databasev1alpha1.TerzoSpec{Image: unitTerzoImage},
	}
	mustNoErr(t, cl.Create(ctx, inst))

	keepSuccess := int32(2)
	keepFailed := int32(2)
	deadlineSecs := int64(120)
	maxFailures := int32(2)
	freshSecs := int64(600)
	key := types.NamespacedName{Name: name, Namespace: unitNamespace}
	sched := &databasev1alpha1.TerzoBackupSchedule{
		ObjectMeta: metav1.ObjectMeta{
			Name:              key.Name,
			Namespace:         unitNamespace,
			CreationTimestamp: metav1.NewTime(*now),
		},
		Spec: databasev1alpha1.TerzoBackupScheduleSpec{
			InstanceName:              unitBackupInstanceName,
			Schedule:                  testCronEvery5Min,
			TimeZone:                  defaultTimeZone,
			ConcurrencyPolicy:         databasev1alpha1.TerzoBackupConcurrencyPolicyForbid,
			StartingDeadlineSeconds:   &deadlineSecs,
			FreshnessThresholdSeconds: &freshSecs,
			MaxConsecutiveFailures:    &maxFailures,
			BackupTemplate: databasev1alpha1.TerzoBackupTemplateSpec{
				StorageClaimName: unitBackupPVCName,
				DatabaseName:     "SCHEDDB",
				DeletionPolicy:   databasev1alpha1.TerzoBackupDeletionPolicyDelete,
			},
			Retention: databasev1alpha1.TerzoBackupRetentionSpec{
				SuccessfulBackupsHistoryLimit: &keepSuccess,
				FailedBackupsHistoryLimit:     &keepFailed,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, sched))
	return cl, recorder, reconciler, key
}

func markUnitBackupSucceeded(t *testing.T, cl client.Client, name string, completedAt time.Time) {
	t.Helper()
	b := &databasev1alpha1.TerzoBackup{}
	mustNoErr(t, cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: unitNamespace}, b))
	ts := metav1.NewTime(completedAt)
	b.Status.Phase = databasev1alpha1.TerzoBackupPhaseSucceeded
	b.Status.CompletedAt = &ts
	b.Status.ArtifactPath = backupArtifactPath(name)
	mustNoErr(t, cl.Status().Update(context.Background(), b))
}

func markUnitBackupFailed(t *testing.T, cl client.Client, name string) {
	t.Helper()
	b := &databasev1alpha1.TerzoBackup{}
	mustNoErr(t, cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: unitNamespace}, b))
	b.Status.Phase = databasev1alpha1.TerzoBackupPhaseFailed
	mustNoErr(t, cl.Status().Update(context.Background(), b))
}

func testUnitTerzoBackupScheduleLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 10, 0, 10, 0, time.UTC)
	cl, recorder, reconciler, schedKey := newTestBackupScheduleFixture(t, "nightly-sched", &now)

	// Missing schedule reconciles cleanly.
	mustReconcile(t, reconciler, types.NamespacedName{Name: "missing-sched", Namespace: unitNamespace}, 0)

	// Invalid cron reports InvalidSchedule + Degraded with zero next run.
	badKey := types.NamespacedName{Name: "bad-sched", Namespace: unitNamespace}
	mustNoErr(t, cl.Create(ctx, &databasev1alpha1.TerzoBackupSchedule{
		ObjectMeta: metav1.ObjectMeta{Name: badKey.Name, Namespace: unitNamespace, CreationTimestamp: metav1.NewTime(now)},
		Spec: databasev1alpha1.TerzoBackupScheduleSpec{
			InstanceName:   unitBackupInstanceName,
			Schedule:       "not-a-cron",
			BackupTemplate: databasev1alpha1.TerzoBackupTemplateSpec{StorageClaimName: unitBackupPVCName},
		},
	}))
	mustReconcile(t, reconciler, badKey, 0)
	badSched := &databasev1alpha1.TerzoBackupSchedule{}
	mustNoErr(t, cl.Get(ctx, badKey, badSched))
	if badSched.Status.Phase != databasev1alpha1.TerzoBackupSchedulePhaseDegraded || badSched.Status.NextScheduleTime != nil {
		t.Fatalf("invalid schedule status = %+v", badSched.Status)
	}
	mustNoErr(t, cl.Delete(ctx, badSched))

	// Missing target instance reports PrerequisiteMissing.
	orphanKey := types.NamespacedName{Name: "orphan-sched", Namespace: unitNamespace}
	mustNoErr(t, cl.Create(ctx, &databasev1alpha1.TerzoBackupSchedule{
		ObjectMeta: metav1.ObjectMeta{Name: orphanKey.Name, Namespace: unitNamespace, CreationTimestamp: metav1.NewTime(now)},
		Spec: databasev1alpha1.TerzoBackupScheduleSpec{
			InstanceName:   "does-not-exist",
			Schedule:       testCronEvery5Min,
			BackupTemplate: databasev1alpha1.TerzoBackupTemplateSpec{StorageClaimName: unitBackupPVCName},
		},
	}))
	mustReconcile(t, reconciler, orphanKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Delete(ctx, &databasev1alpha1.TerzoBackupSchedule{ObjectMeta: metav1.ObjectMeta{Name: orphanKey.Name, Namespace: unitNamespace}}))

	// Watch mapper routes target Terzo events to matching schedules.
	inst := &databasev1alpha1.Terzo{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: unitBackupInstanceName, Namespace: unitNamespace}, inst))
	mapped := reconciler.requestsForInstance(ctx, inst)
	if len(mapped) != 1 || mapped[0].NamespacedName != schedKey {
		t.Fatalf("requestsForInstance = %+v, want [%s]", mapped, schedKey)
	}

	// Before first due window: Active, NextScheduleTime=10:05, Fresh=False(NoSuccessfulBackupYet).
	res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected positive RequeueAfter, got %v", res.RequeueAfter)
	}
	sched := &databasev1alpha1.TerzoBackupSchedule{}
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if fresh := apimeta.FindStatusCondition(sched.Status.Conditions, databasev1alpha1.ConditionFresh); fresh == nil || fresh.Reason != reasonNoSuccessfulBackupYet {
		t.Fatalf("expected Fresh=False(NoSuccessfulBackupYet), got %+v", fresh)
	}

	// Suspended target instance skips due window cleanly (SBK-5).
	inst.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, inst))
	now = time.Date(2026, 12, 3, 10, 5, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.SkippedCount != 1 || sched.Status.TotalScheduled != 0 {
		t.Fatalf("suspended instance status = %+v", sched.Status)
	}
	inst.Spec.Suspended = false
	mustNoErr(t, cl.Update(ctx, inst))

	// Run #1 instantiated deterministically and idempotently at 10:10.
	now = time.Date(2026, 12, 3, 10, 10, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	run1Name := "nightly-sched-20261203-1010"
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.TotalScheduled != 1 || sched.Status.ActiveBackup != run1Name {
		t.Fatalf("after run1 status = %+v", sched.Status)
	}

	// ConcurrencyPolicy=Forbid blocks 10:15 while run1 is active, then runs once run1 completes.
	now = time.Date(2026, 12, 3, 10, 15, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if c := apimeta.FindStatusCondition(sched.Status.Conditions, databasev1alpha1.ConditionDegraded); c == nil || c.Reason != reasonConcurrencyBlocked {
		t.Fatalf("expected ConcurrencyBlocked, got %+v", c)
	}

	now = time.Date(2026, 12, 3, 10, 15, 20, 0, time.UTC)
	markUnitBackupSucceeded(t, cl, run1Name, now)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	run2Name := "nightly-sched-20261203-1015"
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: run2Name, Namespace: unitNamespace}, &databasev1alpha1.TerzoBackup{}))

	// ConcurrencyPolicy=Skip skips 10:20 while run2 is active.
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	sched.Spec.ConcurrencyPolicy = databasev1alpha1.TerzoBackupConcurrencyPolicySkip
	mustNoErr(t, cl.Update(ctx, sched))
	now = time.Date(2026, 12, 3, 10, 20, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.SkippedCount != 2 {
		t.Fatalf("SkippedCount = %d, want 2", sched.Status.SkippedCount)
	}

	// Complete run2 and run3 -> retention (limit=2) prunes run1 while keeping manual backups untouched.
	manual := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-keep", Namespace: unitNamespace},
		Spec:       databasev1alpha1.TerzoBackupSpec{InstanceName: unitBackupInstanceName, StorageClaimName: unitBackupPVCName},
	}
	mustNoErr(t, cl.Create(ctx, manual))

	markUnitBackupSucceeded(t, cl, run2Name, time.Date(2026, 12, 3, 10, 20, 30, 0, time.UTC))
	now = time.Date(2026, 12, 3, 10, 25, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	run3Name := "nightly-sched-20261203-1025"
	markUnitBackupSucceeded(t, cl, run3Name, now.Add(15*time.Second))
	now = now.Add(20 * time.Second)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)

	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.PrunedCount != 1 || sched.Status.LastPrunedBackup != run1Name || sched.Status.RetainedSuccessful != 2 {
		t.Fatalf("retention pruning status = %+v", sched.Status)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: run1Name, Namespace: unitNamespace}, &databasev1alpha1.TerzoBackup{}); err == nil {
		t.Fatalf("expected %s to be pruned", run1Name)
	}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: manual.Name, Namespace: unitNamespace}, &databasev1alpha1.TerzoBackup{}))

	evts := drainEvents(recorder)
	if countEventsContaining(evts, "ScheduledBackupCreated") == 0 ||
		countEventsContaining(evts, "ScheduledBackupPruned") == 0 ||
		countEventsContaining(evts, "ScheduledBackupSkipped") == 0 {
		t.Fatalf("missing expected lifecycle events: %v", evts)
	}
}

func testUnitTerzoBackupScheduleFreshnessAndPause(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 10, 0, 10, 0, time.UTC)
	cl, recorder, reconciler, schedKey := newTestBackupScheduleFixture(t, "fresh-sched", &now)

	// Run #1 succeeds at 10:05:20 -> Fresh=True.
	now = time.Date(2026, 12, 3, 10, 5, 5, 0, time.UTC)
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	run1 := "fresh-sched-20261203-1005"
	markUnitBackupSucceeded(t, cl, run1, time.Date(2026, 12, 3, 10, 5, 20, 0, time.UTC))
	now = time.Date(2026, 12, 3, 10, 5, 25, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)

	// Jump 23 minutes forward -> 4 missed windows beyond 120s deadline + BackupStale (SBK-5/SBK-7).
	now = time.Date(2026, 12, 3, 10, 28, 30, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	sched := &databasev1alpha1.TerzoBackupSchedule{}
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.MissedCount != 4 || sched.Status.LastMissedTime == nil {
		t.Fatalf("expected 4 missed windows, got MissedCount=%d", sched.Status.MissedCount)
	}
	if fresh := apimeta.FindStatusCondition(sched.Status.Conditions, databasev1alpha1.ConditionFresh); fresh == nil || fresh.Reason != reasonBackupStale {
		t.Fatalf("expected BackupStale, got %+v", fresh)
	}

	// Two consecutive failures degrade schedule (SBK-8), then next success recovers.
	now = time.Date(2026, 12, 3, 10, 30, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	markUnitBackupFailed(t, cl, "fresh-sched-20261203-1030")

	now = time.Date(2026, 12, 3, 10, 35, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	markUnitBackupFailed(t, cl, "fresh-sched-20261203-1035")

	now = time.Date(2026, 12, 3, 10, 35, 20, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.ConsecutiveFailures != 2 {
		t.Fatalf("ConsecutiveFailures = %d, want 2", sched.Status.ConsecutiveFailures)
	}
	if fresh := apimeta.FindStatusCondition(sched.Status.Conditions, databasev1alpha1.ConditionFresh); fresh == nil || fresh.Reason != reasonConsecutiveFailures {
		t.Fatalf("expected ConsecutiveFailures degradation, got %+v", fresh)
	}

	now = time.Date(2026, 12, 3, 10, 40, 5, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	now = time.Date(2026, 12, 3, 10, 40, 20, 0, time.UTC)
	markUnitBackupSucceeded(t, cl, "fresh-sched-20261203-1040", now)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.ConsecutiveFailures != 0 || sched.Status.Phase != databasev1alpha1.TerzoBackupSchedulePhaseActive {
		t.Fatalf("expected Active recovery with ConsecutiveFailures=0, got %+v", sched.Status)
	}

	// MaxAgeSeconds prunes run1 (35m old) while preserving sole newest Succeeded backup.
	maxAge := int64(300)
	sched.Spec.Retention.MaxAgeSeconds = &maxAge
	mustNoErr(t, cl.Update(ctx, sched))
	now = time.Date(2026, 12, 3, 10, 41, 0, 0, time.UTC)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.RetainedSuccessful != 1 {
		t.Fatalf("RetainedSuccessful = %d, want 1 after MaxAgeSeconds prune", sched.Status.RetainedSuccessful)
	}

	// Pause for 3 hours and resume cleanly without inflating MissedCount (SBK-3).
	missedBefore := sched.Status.MissedCount
	sched.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, sched))
	mustReconcile(t, reconciler, schedKey, 0)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.Phase != databasev1alpha1.TerzoBackupSchedulePhasePaused || sched.Status.NextScheduleTime != nil {
		t.Fatalf("paused status = %+v", sched.Status)
	}

	now = now.Add(3 * time.Hour)
	sched.Spec.Suspended = false
	mustNoErr(t, cl.Update(ctx, sched))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: schedKey})
	mustNoErr(t, err)
	mustNoErr(t, cl.Get(ctx, schedKey, sched))
	if sched.Status.MissedCount != missedBefore {
		t.Fatalf("MissedCount inflated during pause from %d to %d", missedBefore, sched.Status.MissedCount)
	}
	if len(sched.Status.RecentRuns) == 0 {
		t.Fatal("expected RecentRuns audit records (SBK-9)")
	}

	evts := drainEvents(recorder)
	for _, want := range []string{"ScheduledBackupMissed", "BackupFreshnessStale", "BackupScheduleDegraded", "SchedulePaused", "ScheduleResumed"} {
		if countEventsContaining(evts, want) == 0 {
			t.Fatalf("expected event %q in %v", want, evts)
		}
	}
}
