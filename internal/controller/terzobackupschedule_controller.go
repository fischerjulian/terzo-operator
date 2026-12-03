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
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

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
	labelBackupSchedule         = "database.terzo.io/schedule"
	labelScheduledFor           = "database.terzo.io/scheduled-for"
	annotationScheduledForTime  = "database.terzo.io/scheduled-for-time"
	reasonInvalidSchedule       = "InvalidSchedule"
	reasonSchedulePaused        = "SchedulePaused"
	reasonScheduleActive        = "ScheduleActive"
	reasonNoSuccessfulBackupYet = "NoSuccessfulBackupYet"
	reasonBackupFresh           = "BackupFresh"
	reasonBackupStale           = "BackupStale"
	reasonConsecutiveFailures   = "ConsecutiveFailures"
	reasonConcurrencyBlocked    = "ConcurrencyBlocked"

	defaultSuccessfulHistoryLimit = 5
	defaultFailedHistoryLimit     = 3
	defaultMaxConsecutiveFailures = 2
	minDefaultFreshnessThreshold  = 2 * time.Minute
	maxRecentRunsRecorded         = 10
)

// TerzoBackupScheduleReconciler reconciles a TerzoBackupSchedule object (UC-SBK).
type TerzoBackupScheduleReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// Now returns the current wall-clock time; injectable for deterministic tests.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackupschedules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackupschedules/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackupschedules/finalizers,verbs=update
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzobackups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=database.terzo.io,resources=terzoes,verbs=get;list;watch

// Reconcile evaluates a TerzoBackupSchedule's cron expression and IANA timezone,
// enforces bounded history retention (SBK-6), instantiates deterministic owned
// TerzoBackup CRs on due windows with Forbid/Skip concurrency and deadline
// handling (SBK-1..SBK-5), and publishes truthful freshness, failure, and
// recent-run audit signals (SBK-7..SBK-9).
//
// Pre-conditions: TerzoBackupSchedule has passed structural API/CEL validation
// and names a target Terzo instance in the same namespace.
// Post-conditions: owned TerzoBackup CRs are instantiated deterministically per
// scheduled minute, expired/excess backups are pruned via Delete (respecting
// TerzoBackup's DBK-2 active-restore finalizer), and status reflects exact
// schedule posture, NextScheduleTime, LastSuccessfulTime, Fresh, and RecentRuns.
// Invariants: duplicate TerzoBackups for the same scheduled minute are never
// created, retention never automatically deletes the sole newest Succeeded
// backup, Fresh is never True before a real backup succeeds or while stale /
// degraded by consecutive failures, and status updates use retry.RetryOnConflict.
// Reconcile-trigger conditions: TerzoBackupSchedule create/update/delete, owned
// TerzoBackup status transitions/deletions, target Terzo status/spec changes,
// or bounded RequeueAfter for the next scheduled window or freshness boundary.
func (r *TerzoBackupScheduleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("terzobackupschedule", req.NamespacedName)
	sched := &databasev1alpha1.TerzoBackupSchedule{}
	if err := r.Get(ctx, req.NamespacedName, sched); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	now := r.currentTime().UTC()

	parsed, err := parseCronSchedule(sched.Spec.Schedule, sched.Spec.TimeZone)
	if err != nil {
		msg := err.Error()
		log.Info("backup schedule invalid", "reason", msg)
		if !hasDegradedReasonAndMessage(sched.Status.Conditions, reasonInvalidSchedule, msg) {
			r.event(sched, corev1.EventTypeWarning, reasonInvalidSchedule, msg)
		}
		if statusErr := r.updateScheduleStatus(ctx, req.NamespacedName, func(st *databasev1alpha1.TerzoBackupScheduleStatus) {
			st.ObservedGeneration = sched.Generation
			st.Phase = databasev1alpha1.TerzoBackupSchedulePhaseDegraded
			st.NextScheduleTime = nil
			setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionScheduleActive, metav1.ConditionFalse, reasonInvalidSchedule, msg, sched.Generation)
			setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionFresh, metav1.ConditionFalse, reasonInvalidSchedule, msg, sched.Generation)
			setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionProgressing, metav1.ConditionFalse, reasonInvalidSchedule, msg, sched.Generation)
			setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionDegraded, metav1.ConditionTrue, reasonInvalidSchedule, msg, sched.Generation)
		}); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, nil
	}

	owned, err := r.listOwnedBackups(ctx, sched)
	if err != nil {
		return ctrl.Result{}, err
	}

	prunedDelta, lastPruned, err := r.applyRetention(ctx, sched, owned, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if prunedDelta > 0 {
		// Re-list after issuing Deletes so retained counts & history reflect live state.
		owned, err = r.listOwnedBackups(ctx, sched)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	summary := summarizeOwnedBackups(sched, owned)
	summary.prunedDelta = prunedDelta
	summary.lastPruned = lastPruned

	if sched.Spec.Suspended {
		return r.reconcilePausedSchedule(ctx, req.NamespacedName, sched, parsed, summary, now)
	}

	instance := &databasev1alpha1.Terzo{}
	instanceKey := types.NamespacedName{Namespace: sched.Namespace, Name: sched.Spec.InstanceName}
	if err := r.Get(ctx, instanceKey, instance); err != nil {
		msg := fmt.Sprintf("target Terzo instance %s is missing", sched.Spec.InstanceName)
		if !apierrors.IsNotFound(err) {
			msg = fmt.Sprintf("read Terzo instance %s: %v", sched.Spec.InstanceName, err)
		}
		log.Info("backup schedule blocked by missing target instance", "reason", msg)
		if !hasDegradedReasonAndMessage(sched.Status.Conditions, reasonPrerequisiteMissing, msg) {
			r.event(sched, corev1.EventTypeWarning, reasonPrerequisiteMissing, msg)
		}
		nextRun, _ := parsed.Next(now)
		if statusErr := r.publishScheduleStatus(ctx, req.NamespacedName, sched, parsed, summary, now, nextRun, scheduleOutcome{
			blockedReason:  reasonPrerequisiteMissing,
			blockedMessage: msg,
			activeFlag:     false,
		}); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
	}

	wasPaused := sched.Status.Phase == databasev1alpha1.TerzoBackupSchedulePhasePaused
	if wasPaused {
		r.event(sched, corev1.EventTypeNormal, "ScheduleResumed", "Backup schedule resumed (spec.suspended=false)")
	}

	since := baselineCursor(sched, now)
	if wasPaused {
		// Windows elapsed while intentionally paused are not missed runs; resume
		// cleanly from now and wait for the next scheduled window (SBK-3).
		since = now
	}
	latestDue, dueCount := parsed.collectDueWindows(since, now)
	nextRun, _ := parsed.Next(now)
	outcome := scheduleOutcome{activeFlag: true}
	if wasPaused {
		t := metav1.NewTime(now)
		outcome.newLastScheduleTime = &t
	}

	if instance.Spec.Suspended {
		msg := fmt.Sprintf("target Terzo instance %s is suspended", instance.Name)
		outcome.activeFlag = false
		outcome.blockedReason = reasonInstanceSuspended
		outcome.blockedMessage = msg
		if dueCount > 0 {
			outcome.skippedDelta = dueCount
			outcome.newLastScheduleTime = &metav1.Time{Time: latestDue}
			r.event(sched, corev1.EventTypeWarning, "ScheduledBackupBlocked",
				fmt.Sprintf("Skipped %d scheduled backup window(s) through %s because target Terzo %s is suspended",
					dueCount, latestDue.Format(time.RFC3339), instance.Name))
		}
	} else if maintEnd, inMaint := instanceMaintenanceWindowOpen(instance, now); inMaint {
		// MWM-7: coordinate scheduled backups with the target instance's active maintenance window.
		if dueCount > 0 {
			msg := fmt.Sprintf("target Terzo instance %s is inside an open maintenance window until %s",
				instance.Name, formatNextWindowTime(maintEnd))
			outcome.blockedReason = reasonMaintenanceWindowActive
			outcome.blockedMessage = msg
			outcome.maintenanceEnd = maintEnd
			if !hasDegradedReasonAndMessage(sched.Status.Conditions, reasonMaintenanceWindowActive, msg) {
				r.event(sched, corev1.EventTypeWarning, "ScheduledBackupDeferredByMaintenance", msg)
			}
		}
	} else if dueCount > 0 {
		if err := r.handleDueWindows(ctx, sched, summary, latestDue, dueCount, now, &outcome); err != nil {
			return ctrl.Result{}, err
		}
		if outcome.createdBackup != nil {
			owned = append([]*databasev1alpha1.TerzoBackup{outcome.createdBackup}, owned...)
			summary = summarizeOwnedBackups(sched, owned)
			summary.prunedDelta = prunedDelta
			summary.lastPruned = lastPruned
		}
	}

	if err := r.publishScheduleStatus(ctx, req.NamespacedName, sched, parsed, summary, now, nextRun, outcome); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: nextRequeueDelay(sched, parsed, summary, now, nextRun, outcome)}, nil
}

type ownedBackupSummary struct {
	activeName               string
	lastSuccessfulTime       *metav1.Time
	lastSuccessfulBackupName string
	lastFailedTime           *metav1.Time
	lastFailedBackupName     string
	consecutiveFailures      int32
	retainedSuccessful       int32
	retainedFailed           int32
	recentRuns               []databasev1alpha1.TerzoScheduledBackupRecord
	prunedDelta              int64
	lastPruned               string
}

type scheduleOutcome struct {
	activeFlag          bool
	blockedReason       string
	blockedMessage      string
	maintenanceEnd      *metav1.Time
	newLastScheduleTime *metav1.Time
	createdBackup       *databasev1alpha1.TerzoBackup
	createdNew          bool
	missedDelta         int64
	lastMissedTime      *metav1.Time
	skippedDelta        int64
}

func (r *TerzoBackupScheduleReconciler) handleDueWindows(
	ctx context.Context,
	sched *databasev1alpha1.TerzoBackupSchedule,
	summary ownedBackupSummary,
	latestDue time.Time,
	dueCount int64,
	now time.Time,
	outcome *scheduleOutcome,
) error {
	if dueCount > 1 {
		outcome.missedDelta += dueCount - 1
		t := metav1.NewTime(latestDue)
		outcome.lastMissedTime = &t
		r.event(sched, corev1.EventTypeWarning, "ScheduledBackupMissed",
			fmt.Sprintf("Missed %d scheduled backup window(s) prior to %s", dueCount-1, latestDue.Format(time.RFC3339)))
	}

	if sched.Spec.StartingDeadlineSeconds != nil {
		deadline := time.Duration(*sched.Spec.StartingDeadlineSeconds) * time.Second
		if now.Sub(latestDue) > deadline {
			outcome.missedDelta++
			t := metav1.NewTime(latestDue)
			outcome.lastMissedTime = &t
			outcome.newLastScheduleTime = &t
			r.event(sched, corev1.EventTypeWarning, "ScheduledBackupMissed",
				fmt.Sprintf("Scheduled backup window %s exceeded startingDeadlineSeconds (%ds)",
					latestDue.Format(time.RFC3339), *sched.Spec.StartingDeadlineSeconds))
			return nil
		}
	}

	if summary.activeName != "" {
		if effectiveConcurrencyPolicy(sched) == databasev1alpha1.TerzoBackupConcurrencyPolicySkip {
			outcome.skippedDelta++
			t := metav1.NewTime(latestDue)
			outcome.newLastScheduleTime = &t
			r.event(sched, corev1.EventTypeWarning, "ScheduledBackupSkipped",
				fmt.Sprintf("Skipped scheduled window %s because backup %s is still active",
					latestDue.Format(time.RFC3339), summary.activeName))
			return nil
		}
		outcome.blockedReason = reasonConcurrencyBlocked
		outcome.blockedMessage = fmt.Sprintf("waiting for active scheduled backup %s to complete before running window %s",
			summary.activeName, latestDue.Format(time.RFC3339))
		return nil
	}

	backup := desiredScheduledBackup(sched, latestDue)
	if err := controllerutil.SetControllerReference(sched, backup, r.Scheme); err != nil {
		return fmt.Errorf("set owner reference on scheduled TerzoBackup: %w", err)
	}
	if err := r.Create(ctx, backup); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			r.event(sched, corev1.EventTypeWarning, "ScheduledBackupCreateFailed", err.Error())
			return fmt.Errorf("create scheduled TerzoBackup %s: %w", backup.Name, err)
		}
		existing := &databasev1alpha1.TerzoBackup{}
		if getErr := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: backup.Name}, existing); getErr == nil {
			backup = existing
		}
	} else {
		outcome.createdNew = true
		r.event(sched, corev1.EventTypeNormal, "ScheduledBackupCreated",
			fmt.Sprintf("Created scheduled TerzoBackup %s for window %s", backup.Name, latestDue.Format(time.RFC3339)))
	}

	t := metav1.NewTime(latestDue)
	outcome.newLastScheduleTime = &t
	outcome.createdBackup = backup
	return nil
}

func (r *TerzoBackupScheduleReconciler) reconcilePausedSchedule(
	ctx context.Context,
	key types.NamespacedName,
	sched *databasev1alpha1.TerzoBackupSchedule,
	parsed *cronSchedule,
	summary ownedBackupSummary,
	now time.Time,
) (ctrl.Result, error) {
	if sched.Status.Phase != databasev1alpha1.TerzoBackupSchedulePhasePaused {
		r.event(sched, corev1.EventTypeNormal, reasonSchedulePaused, "Backup schedule is paused (spec.suspended=true)")
	}
	freshStatus, freshReason, freshMsg := evaluateFreshness(sched, parsed, summary, now)
	if err := r.updateScheduleStatus(ctx, key, func(st *databasev1alpha1.TerzoBackupScheduleStatus) {
		applySummaryToStatus(st, sched, summary)
		st.ObservedGeneration = sched.Generation
		st.Phase = databasev1alpha1.TerzoBackupSchedulePhasePaused
		st.NextScheduleTime = nil
		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionScheduleActive, metav1.ConditionFalse,
			reasonSchedulePaused, "Schedule is paused via spec.suspended=true", sched.Generation)
		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionFresh, freshStatus,
			freshReason, freshMsg, sched.Generation)
		progStatus, progReason, progMsg := progressingCondition(summary.activeName)
		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionProgressing, progStatus, progReason, progMsg, sched.Generation)
		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionDegraded, metav1.ConditionFalse,
			reasonSchedulePaused, "Schedule is intentionally paused", sched.Generation)
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *TerzoBackupScheduleReconciler) publishScheduleStatus(
	ctx context.Context,
	key types.NamespacedName,
	sched *databasev1alpha1.TerzoBackupSchedule,
	parsed *cronSchedule,
	summary ownedBackupSummary,
	now, nextRun time.Time,
	outcome scheduleOutcome,
) error {
	freshStatus, freshReason, freshMsg := evaluateFreshness(sched, parsed, summary, now)
	maxFailures := effectiveMaxConsecutiveFailures(sched)

	phase := databasev1alpha1.TerzoBackupSchedulePhaseActive
	degradedStatus := metav1.ConditionFalse
	degradedReason := reasonAsExpected
	degradedMsg := "Backup schedule is active and healthy"

	switch {
	case outcome.blockedReason != "":
		phase = databasev1alpha1.TerzoBackupSchedulePhaseDegraded
		degradedStatus = metav1.ConditionTrue
		degradedReason = outcome.blockedReason
		degradedMsg = outcome.blockedMessage
	case summary.consecutiveFailures >= maxFailures:
		phase = databasev1alpha1.TerzoBackupSchedulePhaseDegraded
		degradedStatus = metav1.ConditionTrue
		degradedReason = reasonConsecutiveFailures
		degradedMsg = freshMsg
		if !hasDegradedReasonAndMessage(sched.Status.Conditions, reasonConsecutiveFailures, degradedMsg) {
			r.event(sched, corev1.EventTypeWarning, "BackupScheduleDegraded", degradedMsg)
		}
	case freshReason == reasonBackupStale:
		phase = databasev1alpha1.TerzoBackupSchedulePhaseDegraded
		degradedStatus = metav1.ConditionTrue
		degradedReason = reasonBackupStale
		degradedMsg = freshMsg
		if !hasDegradedReasonAndMessage(sched.Status.Conditions, reasonBackupStale, degradedMsg) {
			r.event(sched, corev1.EventTypeWarning, "BackupFreshnessStale", degradedMsg)
		}
	}

	activeStatus := metav1.ConditionTrue
	activeReason := reasonScheduleActive
	activeMsg := fmt.Sprintf("Schedule %q (%s) is active", sched.Spec.Schedule, effectiveTimeZone(sched))
	if !outcome.activeFlag {
		activeStatus = metav1.ConditionFalse
		activeReason = outcome.blockedReason
		activeMsg = outcome.blockedMessage
	}

	return r.updateScheduleStatus(ctx, key, func(st *databasev1alpha1.TerzoBackupScheduleStatus) {
		applySummaryToStatus(st, sched, summary)
		st.ObservedGeneration = sched.Generation
		st.Phase = phase
		if !nextRun.IsZero() {
			t := metav1.NewTime(nextRun)
			st.NextScheduleTime = &t
		}
		if outcome.newLastScheduleTime != nil {
			st.LastScheduleTime = outcome.newLastScheduleTime.DeepCopy()
		}
		if outcome.createdBackup != nil {
			st.LastBackupName = outcome.createdBackup.Name
		}
		if outcome.createdNew {
			st.TotalScheduled++
		}
		if outcome.missedDelta > 0 {
			st.MissedCount += outcome.missedDelta
			if outcome.lastMissedTime != nil {
				st.LastMissedTime = outcome.lastMissedTime.DeepCopy()
			}
		}
		if outcome.skippedDelta > 0 {
			st.SkippedCount += outcome.skippedDelta
		}

		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionScheduleActive, activeStatus, activeReason, activeMsg, sched.Generation)
		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionFresh, freshStatus, freshReason, freshMsg, sched.Generation)
		progStatus, progReason, progMsg := progressingCondition(summary.activeName)
		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionProgressing, progStatus, progReason, progMsg, sched.Generation)
		setScheduleCondition(&st.Conditions, databasev1alpha1.ConditionDegraded, degradedStatus, degradedReason, degradedMsg, sched.Generation)
	})
}

func applySummaryToStatus(
	st *databasev1alpha1.TerzoBackupScheduleStatus,
	_ *databasev1alpha1.TerzoBackupSchedule,
	summary ownedBackupSummary,
) {
	st.ActiveBackup = summary.activeName
	if summary.lastSuccessfulTime != nil &&
		(st.LastSuccessfulTime == nil || !summary.lastSuccessfulTime.Before(st.LastSuccessfulTime)) {
		st.LastSuccessfulTime = summary.lastSuccessfulTime.DeepCopy()
		st.LastSuccessfulBackupName = summary.lastSuccessfulBackupName
	}
	if summary.lastFailedTime != nil &&
		(st.LastFailedTime == nil || !summary.lastFailedTime.Before(st.LastFailedTime)) {
		st.LastFailedTime = summary.lastFailedTime.DeepCopy()
		st.LastFailedBackupName = summary.lastFailedBackupName
	}
	st.ConsecutiveFailures = summary.consecutiveFailures
	st.RetainedSuccessful = summary.retainedSuccessful
	st.RetainedFailed = summary.retainedFailed
	if summary.prunedDelta > 0 {
		st.PrunedCount += summary.prunedDelta
		st.LastPrunedBackup = summary.lastPruned
	}
	st.RecentRuns = summary.recentRuns
}

func (r *TerzoBackupScheduleReconciler) listOwnedBackups(
	ctx context.Context,
	sched *databasev1alpha1.TerzoBackupSchedule,
) ([]*databasev1alpha1.TerzoBackup, error) {
	list := &databasev1alpha1.TerzoBackupList{}
	if err := r.List(ctx, list,
		client.InNamespace(sched.Namespace),
		client.MatchingLabels{labelBackupSchedule: sched.Name},
	); err != nil {
		return nil, fmt.Errorf("list scheduled TerzoBackups: %w", err)
	}
	owned := make([]*databasev1alpha1.TerzoBackup, 0, len(list.Items))
	for i := range list.Items {
		b := list.Items[i].DeepCopy()
		if metav1.IsControlledBy(b, sched) {
			owned = append(owned, b)
		}
	}
	sort.Slice(owned, func(i, j int) bool {
		ti := scheduledBackupTime(owned[i])
		tj := scheduledBackupTime(owned[j])
		if !ti.Equal(tj) {
			return ti.After(tj) // newest first
		}
		return owned[i].Name > owned[j].Name
	})
	return owned, nil
}

func (r *TerzoBackupScheduleReconciler) applyRetention(
	ctx context.Context,
	sched *databasev1alpha1.TerzoBackupSchedule,
	owned []*databasev1alpha1.TerzoBackup,
	now time.Time,
) (int64, string, error) {
	keepSuccess := effectiveSuccessfulHistoryLimit(sched)
	keepFailed := effectiveFailedHistoryLimit(sched)
	var maxAge time.Duration
	if sched.Spec.Retention.MaxAgeSeconds != nil && *sched.Spec.Retention.MaxAgeSeconds > 0 {
		maxAge = time.Duration(*sched.Spec.Retention.MaxAgeSeconds) * time.Second
	}

	var succeeded []*databasev1alpha1.TerzoBackup
	var failed []*databasev1alpha1.TerzoBackup
	for _, b := range owned {
		if !b.DeletionTimestamp.IsZero() {
			continue
		}
		switch b.Status.Phase {
		case databasev1alpha1.TerzoBackupPhaseSucceeded:
			succeeded = append(succeeded, b)
		case databasev1alpha1.TerzoBackupPhaseFailed:
			failed = append(failed, b)
		}
	}

	var toDelete []*databasev1alpha1.TerzoBackup
	for idx, b := range succeeded {
		// Safety invariant (SBK-6): never automatically prune the single newest Succeeded backup.
		if idx == 0 {
			continue
		}
		exceedsCount := idx >= keepSuccess
		exceedsAge := false
		if maxAge > 0 {
			refTime := scheduledBackupTime(b)
			if b.Status.CompletedAt != nil {
				refTime = b.Status.CompletedAt.Time
			}
			if now.Sub(refTime) > maxAge {
				exceedsAge = true
			}
		}
		if exceedsCount || exceedsAge {
			toDelete = append(toDelete, b)
		}
	}
	for idx, b := range failed {
		if idx >= keepFailed {
			toDelete = append(toDelete, b)
		}
	}

	var pruned int64
	var lastPruned string
	for _, b := range toDelete {
		if err := r.Delete(ctx, b); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return pruned, lastPruned, fmt.Errorf("prune scheduled TerzoBackup %s: %w", b.Name, err)
		}
		pruned++
		lastPruned = b.Name
		r.event(sched, corev1.EventTypeNormal, "ScheduledBackupPruned",
			fmt.Sprintf("Pruned scheduled TerzoBackup %s (phase=%s, deletionPolicy=%s) per retention policy",
				b.Name, b.Status.Phase, backupDeletionPolicy(b)))
	}
	return pruned, lastPruned, nil
}

func summarizeOwnedBackups(
	sched *databasev1alpha1.TerzoBackupSchedule,
	owned []*databasev1alpha1.TerzoBackup,
) ownedBackupSummary {
	var summary ownedBackupSummary

	countingFailures := true
	for _, b := range owned {
		if len(summary.recentRuns) < maxRecentRunsRecorded {
			summary.recentRuns = append(summary.recentRuns, databasev1alpha1.TerzoScheduledBackupRecord{
				Name:         b.Name,
				ScheduledFor: metav1.NewTime(scheduledBackupTime(b)),
				Phase:        b.Status.Phase,
				CompletedAt:  b.Status.CompletedAt.DeepCopy(),
				ArtifactPath: b.Status.ArtifactPath,
			})
		}

		deleting := !b.DeletionTimestamp.IsZero()
		switch b.Status.Phase {
		case databasev1alpha1.TerzoBackupPhaseSucceeded:
			countingFailures = false
			if !deleting {
				summary.retainedSuccessful++
			}
			completed := scheduledBackupTime(b)
			if b.Status.CompletedAt != nil {
				completed = b.Status.CompletedAt.UTC()
			}
			if summary.lastSuccessfulTime == nil || completed.After(summary.lastSuccessfulTime.Time) {
				t := metav1.NewTime(completed)
				summary.lastSuccessfulTime = &t
				summary.lastSuccessfulBackupName = b.Name
			}
		case databasev1alpha1.TerzoBackupPhaseFailed:
			if countingFailures {
				summary.consecutiveFailures++
			}
			if !deleting {
				summary.retainedFailed++
			}
			failedAt := scheduledBackupTime(b)
			if summary.lastFailedTime == nil || failedAt.After(summary.lastFailedTime.Time) {
				t := metav1.NewTime(failedAt)
				summary.lastFailedTime = &t
				summary.lastFailedBackupName = b.Name
			}
		default:
			if !deleting && summary.activeName == "" {
				summary.activeName = b.Name
			}
		}
	}

	// Preserve previously recorded last success/failure if owned backups were pruned
	// or deleted and the historical timestamp is strictly newer than observed owned runs.
	if sched.Status.LastSuccessfulTime != nil &&
		(summary.lastSuccessfulTime == nil || sched.Status.LastSuccessfulTime.After(summary.lastSuccessfulTime.Time)) {
		summary.lastSuccessfulTime = sched.Status.LastSuccessfulTime.DeepCopy()
		summary.lastSuccessfulBackupName = sched.Status.LastSuccessfulBackupName
	}
	if sched.Status.LastFailedTime != nil &&
		(summary.lastFailedTime == nil || sched.Status.LastFailedTime.After(summary.lastFailedTime.Time)) {
		summary.lastFailedTime = sched.Status.LastFailedTime.DeepCopy()
		summary.lastFailedBackupName = sched.Status.LastFailedBackupName
	}

	// If a newer successful backup was already recorded than the latest owned failure,
	// reset consecutive failure count cleanly.
	if summary.lastSuccessfulTime != nil && summary.lastFailedTime != nil &&
		summary.lastSuccessfulTime.After(summary.lastFailedTime.Time) {
		summary.consecutiveFailures = 0
	}
	return summary
}

func evaluateFreshness(
	sched *databasev1alpha1.TerzoBackupSchedule,
	parsed *cronSchedule,
	summary ownedBackupSummary,
	now time.Time,
) (metav1.ConditionStatus, string, string) {
	threshold := effectiveFreshnessThreshold(sched, parsed, now)
	maxFailures := effectiveMaxConsecutiveFailures(sched)
	if summary.consecutiveFailures >= maxFailures {
		return metav1.ConditionFalse, reasonConsecutiveFailures, fmt.Sprintf(
			"%d consecutive scheduled backup run(s) failed (threshold %d); latest failure: %s",
			summary.consecutiveFailures, maxFailures, summary.lastFailedBackupName,
		)
	}
	if summary.lastSuccessfulTime == nil {
		created := sched.CreationTimestamp.UTC()
		if !created.IsZero() && now.Sub(created) > threshold {
			return metav1.ConditionFalse, reasonBackupStale, fmt.Sprintf(
				"no scheduled backup has succeeded within freshness threshold %s since schedule creation",
				threshold,
			)
		}
		return metav1.ConditionFalse, reasonNoSuccessfulBackupYet, "Waiting for the first scheduled backup to succeed"
	}

	age := now.Sub(summary.lastSuccessfulTime.UTC())
	if age < 0 {
		age = 0
	}
	if age > threshold {
		return metav1.ConditionFalse, reasonBackupStale, fmt.Sprintf(
			"latest successful backup %s is %s old (freshness threshold %s)",
			summary.lastSuccessfulBackupName, age.Truncate(time.Second), threshold,
		)
	}
	return metav1.ConditionTrue, reasonBackupFresh, fmt.Sprintf(
		"latest successful backup %s completed %s ago (freshness threshold %s)",
		summary.lastSuccessfulBackupName, age.Truncate(time.Second), threshold,
	)
}

func progressingCondition(activeName string) (metav1.ConditionStatus, string, string) {
	if activeName != "" {
		return metav1.ConditionTrue, "BackupRunning", fmt.Sprintf("Scheduled backup %s is in progress", activeName)
	}
	return metav1.ConditionFalse, "Idle", "No scheduled backup is currently running"
}

func nextRequeueDelay(
	sched *databasev1alpha1.TerzoBackupSchedule,
	parsed *cronSchedule,
	summary ownedBackupSummary,
	now, nextRun time.Time,
	outcome scheduleOutcome,
) time.Duration {
	delay := requeueProgressDelay
	if !nextRun.IsZero() {
		delay = nextRun.Sub(now)
		if delay < time.Second {
			delay = time.Second
		}
	}
	if outcome.blockedReason == reasonConcurrencyBlocked && delay > requeueProgressDelay {
		delay = requeueProgressDelay
	}
	if outcome.blockedReason == reasonMaintenanceWindowActive && outcome.maintenanceEnd != nil {
		untilEnd := outcome.maintenanceEnd.Sub(now) + time.Second
		if untilEnd < time.Second {
			untilEnd = time.Second
		}
		if untilEnd < delay {
			delay = untilEnd
		}
	}
	// Also wake up promptly when backup freshness crosses the SLA boundary even if
	// the next cron window is further out (SBK-7).
	threshold := effectiveFreshnessThreshold(sched, parsed, now)
	var staleAt time.Time
	if summary.lastSuccessfulTime != nil {
		staleAt = summary.lastSuccessfulTime.UTC().Add(threshold)
	} else if !sched.CreationTimestamp.IsZero() {
		staleAt = sched.CreationTimestamp.UTC().Add(threshold)
	}
	if !staleAt.IsZero() && staleAt.After(now) {
		untilStale := staleAt.Sub(now) + time.Second
		if untilStale < delay {
			delay = untilStale
		}
	}
	return delay
}

func desiredScheduledBackup(sched *databasev1alpha1.TerzoBackupSchedule, scheduledFor time.Time) *databasev1alpha1.TerzoBackup {
	name := scheduledBackupName(sched.Name, scheduledFor)
	stamp := scheduledFor.UTC().Format("20060102-1504")
	policy := sched.Spec.BackupTemplate.DeletionPolicy
	if policy == "" {
		policy = databasev1alpha1.TerzoBackupDeletionPolicyRetain
	}
	return &databasev1alpha1.TerzoBackup{
		TypeMeta: metav1.TypeMeta{APIVersion: databasev1alpha1.GroupVersion.String(), Kind: "TerzoBackup"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: sched.Namespace,
			Labels: map[string]string{
				labelAppName:        "terzo-backup",
				labelAppManagedBy:   fieldOwner,
				labelTerzoInstance:  sched.Spec.InstanceName,
				labelBackupSchedule: sched.Name,
				labelScheduledFor:   stamp,
			},
			Annotations: map[string]string{
				annotationScheduledForTime: scheduledFor.UTC().Format(time.RFC3339),
			},
		},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     sched.Spec.InstanceName,
			StorageClaimName: sched.Spec.BackupTemplate.StorageClaimName,
			ObjectStore:      sched.Spec.BackupTemplate.ObjectStore.DeepCopy(),
			DeletionPolicy:   policy,
			DatabaseName:     sched.Spec.BackupTemplate.DatabaseName,
		},
	}
}

// scheduledBackupName builds a deterministic, RFC-1123 <=63-character TerzoBackup
// name for a (scheduleName, scheduledFor UTC minute) tuple.
func scheduledBackupName(scheduleName string, scheduledFor time.Time) string {
	stamp := scheduledFor.UTC().Format("20060102-1504") // 13 chars
	candidate := fmt.Sprintf("%s-%s", scheduleName, stamp)
	if len(candidate) <= 63 {
		return candidate
	}
	sum := sha256.Sum256([]byte(scheduleName))
	hashPrefix := hex.EncodeToString(sum[:4]) // 8 chars
	// Keep 39 chars of prefix + "-" + 8-char hash + "-" + 13-char stamp = 62 chars <= 63.
	trimmed := strings.TrimRight(scheduleName[:39], "-")
	return fmt.Sprintf("%s-%s-%s", trimmed, hashPrefix, stamp)
}

func scheduledBackupTime(b *databasev1alpha1.TerzoBackup) time.Time {
	if raw := b.Annotations[annotationScheduledForTime]; raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			return parsed.UTC()
		}
	}
	return b.CreationTimestamp.UTC()
}

func instanceMaintenanceWindowOpen(instance *databasev1alpha1.Terzo, now time.Time) (*metav1.Time, bool) {
	if !blockScheduledBackupsDuringMaintenance(instance.Spec.MaintenanceWindow) {
		return nil, false
	}
	eval, err := evaluateMaintenanceWindow(instance.Spec.MaintenanceWindow, now)
	if err != nil || !eval.windowOpen {
		return nil, false
	}
	return eval.currentWindowEnd, true
}

func baselineCursor(sched *databasev1alpha1.TerzoBackupSchedule, now time.Time) time.Time {
	if sched.Status.LastScheduleTime != nil && !sched.Status.LastScheduleTime.IsZero() {
		return sched.Status.LastScheduleTime.UTC()
	}
	if !sched.CreationTimestamp.IsZero() {
		return sched.CreationTimestamp.UTC()
	}
	return now
}

func effectiveTimeZone(sched *databasev1alpha1.TerzoBackupSchedule) string {
	if strings.TrimSpace(sched.Spec.TimeZone) == "" {
		return defaultTimeZone
	}
	return strings.TrimSpace(sched.Spec.TimeZone)
}

func effectiveConcurrencyPolicy(sched *databasev1alpha1.TerzoBackupSchedule) databasev1alpha1.TerzoBackupConcurrencyPolicy {
	if sched.Spec.ConcurrencyPolicy == "" {
		return databasev1alpha1.TerzoBackupConcurrencyPolicyForbid
	}
	return sched.Spec.ConcurrencyPolicy
}

func effectiveSuccessfulHistoryLimit(sched *databasev1alpha1.TerzoBackupSchedule) int {
	if sched.Spec.Retention.SuccessfulBackupsHistoryLimit == nil {
		return defaultSuccessfulHistoryLimit
	}
	if *sched.Spec.Retention.SuccessfulBackupsHistoryLimit < 1 {
		return 1
	}
	return int(*sched.Spec.Retention.SuccessfulBackupsHistoryLimit)
}

func effectiveFailedHistoryLimit(sched *databasev1alpha1.TerzoBackupSchedule) int {
	if sched.Spec.Retention.FailedBackupsHistoryLimit == nil {
		return defaultFailedHistoryLimit
	}
	if *sched.Spec.Retention.FailedBackupsHistoryLimit < 0 {
		return 0
	}
	return int(*sched.Spec.Retention.FailedBackupsHistoryLimit)
}

func effectiveMaxConsecutiveFailures(sched *databasev1alpha1.TerzoBackupSchedule) int32 {
	if sched.Spec.MaxConsecutiveFailures == nil || *sched.Spec.MaxConsecutiveFailures < 1 {
		return defaultMaxConsecutiveFailures
	}
	return *sched.Spec.MaxConsecutiveFailures
}

func effectiveFreshnessThreshold(
	sched *databasev1alpha1.TerzoBackupSchedule,
	parsed *cronSchedule,
	now time.Time,
) time.Duration {
	if sched.Spec.FreshnessThresholdSeconds != nil && *sched.Spec.FreshnessThresholdSeconds > 0 {
		return time.Duration(*sched.Spec.FreshnessThresholdSeconds) * time.Second
	}
	cadence := parsed.estimatedCadence(now)
	derived := 2 * cadence
	if derived < minDefaultFreshnessThreshold {
		return minDefaultFreshnessThreshold
	}
	return derived
}

func setScheduleCondition(
	conditions *[]metav1.Condition,
	condType string,
	status metav1.ConditionStatus,
	reason, message string,
	generation int64,
) {
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	})
}

func (r *TerzoBackupScheduleReconciler) updateScheduleStatus(
	ctx context.Context,
	key types.NamespacedName,
	mutate func(*databasev1alpha1.TerzoBackupScheduleStatus),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &databasev1alpha1.TerzoBackupSchedule{}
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

func (r *TerzoBackupScheduleReconciler) event(
	sched *databasev1alpha1.TerzoBackupSchedule,
	eventType, reason, message string,
) {
	if r.Recorder != nil {
		r.Recorder.Eventf(sched, nil, eventType, reason, reason, "%s", message)
	}
}

func (r *TerzoBackupScheduleReconciler) currentTime() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager wires TerzoBackupScheduleReconciler with owned TerzoBackup
// and target Terzo watches.
func (r *TerzoBackupScheduleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&databasev1alpha1.TerzoBackupSchedule{}).
		Owns(&databasev1alpha1.TerzoBackup{}).
		Watches(&databasev1alpha1.Terzo{}, handler.EnqueueRequestsFromMapFunc(r.requestsForInstance)).
		Named("terzobackupschedule").
		Complete(r)
}

func (r *TerzoBackupScheduleReconciler) requestsForInstance(ctx context.Context, object client.Object) []reconcile.Request {
	instance, ok := object.(*databasev1alpha1.Terzo)
	if !ok {
		return nil
	}
	schedules := &databasev1alpha1.TerzoBackupScheduleList{}
	if err := r.List(ctx, schedules, client.InNamespace(instance.Namespace)); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(schedules.Items))
	for i := range schedules.Items {
		if schedules.Items[i].Spec.InstanceName == instance.Name {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: schedules.Items[i].Namespace,
					Name:      schedules.Items[i].Name,
				},
			})
		}
	}
	return requests
}
