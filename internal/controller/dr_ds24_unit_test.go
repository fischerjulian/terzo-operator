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

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	testDS24DBName = "ds24-db"
	testDRS3Creds  = "dr-s3-creds"
	testDRRegion   = "eu-central-1"
)

func testUnitTerzoLifecyclePolicyDefaultsDS24(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Now:      func() time.Time { return now },
	}

	// DS-24 Entry 3: pre-existing retained PVC blocks new same-name instance until adopted.
	retainedPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data-ds24-db-0", Namespace: unitNamespace},
	}
	mustNoErr(t, cl.Create(ctx, retainedPVC))

	key := types.NamespacedName{Name: testDS24DBName, Namespace: unitNamespace}
	delProt := true
	stuckThresh := int32(600)
	inst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:                      unitTerzoImage,
			DeletionProtection:         &delProt,
			StuckCleanupWarningSeconds: &stuckThresh,
			Storage: databasev1alpha1.TerzoStorageSpec{
				RetentionPolicy: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, inst))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)

	mustNoErr(t, cl.Get(ctx, key, inst))
	if !controllerutil.ContainsFinalizer(inst, deletionProtectionFinalizer) {
		t.Fatalf("expected deletion-protection finalizer when spec.deletionProtection=true")
	}
	deg := apimeta.FindStatusCondition(inst.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if deg == nil || deg.Status != metav1.ConditionTrue || deg.Reason != reasonRetainedPVCExists {
		t.Fatalf("expected RetainedPVCExists block, got %+v", deg)
	}
	sts := &appsv1.StatefulSet{}
	if err := cl.Get(ctx, key, sts); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no StatefulSet while retained PVC guard blocks creation, got err=%v", err)
	}

	// Explicit adoption unblocks creation (DS-24 Entry 3).
	inst.Spec.Storage.AdoptExistingPVC = true
	inst.Generation = 2
	mustNoErr(t, cl.Update(ctx, inst))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Fatalf("expected WhenDeleted=Retain, got %v", sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted)
	}

	// DS-24 Entry 2: mutable retentionPolicy updates StatefulSet & status.effectiveRetentionPolicy.
	mustNoErr(t, cl.Get(ctx, key, inst))
	inst.Spec.Storage.RetentionPolicy = appsv1.DeletePersistentVolumeClaimRetentionPolicyType
	inst.Generation = 3
	mustNoErr(t, cl.Update(ctx, inst))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted != appsv1.DeletePersistentVolumeClaimRetentionPolicyType {
		t.Fatalf("expected mutated WhenDeleted=Delete, got %v", sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted)
	}
	mustNoErr(t, cl.Get(ctx, key, inst))
	if inst.Status.EffectiveRetentionPolicy != appsv1.DeletePersistentVolumeClaimRetentionPolicyType ||
		!inst.Status.DeletionProtection || inst.Status.EffectiveStuckCleanupWarningSeconds != 600 {
		t.Fatalf("unexpected DS-24 status fields: %+v", inst.Status)
	}

	// DS-24 Entry 1 & Entry 8: deleting a protected instance blocks and warns after 10 minutes without dropping finalizer.
	mustNoErr(t, cl.Delete(ctx, inst))
	mustNoErr(t, cl.Get(ctx, key, inst))
	now = inst.DeletionTimestamp.Add(2 * time.Minute)
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, key, inst))
	if !controllerutil.ContainsFinalizer(inst, deletionProtectionFinalizer) {
		t.Fatalf("deletion-protection finalizer must remain while spec.deletionProtection=true")
	}
	stuckCond := apimeta.FindStatusCondition(inst.Status.Conditions, databasev1alpha1.ConditionCleanupStuck)
	if stuckCond == nil || stuckCond.Status != metav1.ConditionFalse {
		t.Fatalf("expected CleanupStuck=False at 2m (< 10m), got %+v", stuckCond)
	}

	now = inst.DeletionTimestamp.Add(11 * time.Minute)
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, key, inst))
	if !controllerutil.ContainsFinalizer(inst, deletionProtectionFinalizer) {
		t.Fatalf("finalizer must NEVER be dropped because time elapsed (DS-24 Entry 8)")
	}
	stuckCond = apimeta.FindStatusCondition(inst.Status.Conditions, databasev1alpha1.ConditionCleanupStuck)
	if stuckCond == nil || stuckCond.Status != metav1.ConditionTrue || stuckCond.Reason != reasonCleanupStuck {
		t.Fatalf("expected CleanupStuck=True at 11m, got %+v", stuckCond)
	}

	// Clearing deletionProtection releases the finalizer and finishes deletion cleanly.
	delOff := false
	inst.Spec.DeletionProtection = &delOff
	mustNoErr(t, cl.Update(ctx, inst))
	mustReconcile(t, reconciler, key, 0)
	if err := cl.Get(ctx, key, inst); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Terzo deleted after disabling deletionProtection, got err=%v", err)
	}

	// DS-24 Entry 8 on TerzoBackup: active restore + 11m elapsed triggers CleanupStuck without dropping finalizer.
	bkpNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	bkpRec := &TerzoBackupReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Now:      func() time.Time { return bkpNow },
	}
	bkpThresh := int32(300)
	bkpKey := types.NamespacedName{Name: "ds24-bkp", Namespace: unitNamespace}
	bkp := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:       bkpKey.Name,
			Namespace:  unitNamespace,
			Finalizers: []string{backupCleanupFinalizer},
		},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:               testDS24DBName,
			StorageClaimName:           unitBackupPVCName,
			DeletionPolicy:             databasev1alpha1.TerzoBackupDeletionPolicyRetain,
			StuckCleanupWarningSeconds: &bkpThresh,
		},
	}
	mustNoErr(t, cl.Create(ctx, bkp))
	activeRst := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "ds24-active-rst", Namespace: unitNamespace},
		Spec:       databasev1alpha1.TerzoRestoreSpec{InstanceName: testDS24DBName, BackupName: bkpKey.Name},
	}
	mustNoErr(t, cl.Create(ctx, activeRst))
	mustNoErr(t, cl.Delete(ctx, bkp))
	mustNoErr(t, cl.Get(ctx, bkpKey, bkp))
	bkpNow = bkp.DeletionTimestamp.Add(6 * time.Minute)
	mustReconcile(t, bkpRec, bkpKey, requeueProgressDelay)

	mustNoErr(t, cl.Get(ctx, bkpKey, bkp))
	if !controllerutil.ContainsFinalizer(bkp, backupCleanupFinalizer) {
		t.Fatalf("backup cleanup finalizer must never drop early when blocked by active restore")
	}
	bkpStuck := apimeta.FindStatusCondition(bkp.Status.Conditions, databasev1alpha1.ConditionCleanupStuck)
	if bkpStuck == nil || bkpStuck.Status != metav1.ConditionTrue || bkp.Status.EffectiveStuckCleanupWarningSeconds != 300 {
		t.Fatalf("expected CleanupStuck=True with threshold=300 on TerzoBackup, got cond=%+v thresh=%d", bkpStuck, bkp.Status.EffectiveStuckCleanupWarningSeconds)
	}
}

func testUnitTerzoDisasterRecoveryUCDR(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Now:      func() time.Time { return now },
	}

	// DR-1 / DR-2 validation: site-loss requires distinct siteName and secondarySiteName.
	invalidKey := types.NamespacedName{Name: "dr-invalid", Namespace: unitNamespace}
	invalidInst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: invalidKey.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			DisasterRecovery: &databasev1alpha1.TerzoDisasterRecoverySpec{
				Enabled:           true,
				DisasterScope:     databasev1alpha1.TerzoDRScopeSiteLoss,
				SiteName:          "eu-central",
				SecondarySiteName: "eu-central",
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, invalidInst))
	mustReconcile(t, reconciler, invalidKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, invalidKey, invalidInst))
	deg := apimeta.FindStatusCondition(invalidInst.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if deg == nil || deg.Reason != reasonInvalidDRSpec {
		t.Fatalf("expected InvalidDisasterRecoverySpec for duplicate siteName, got %+v", deg)
	}

	// Create valid off-cluster archive Secret + emergency recovery key Secret.
	mustNoErr(t, cl.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testDRS3Creds, Namespace: unitNamespace},
		Data: map[string][]byte{
			unitAWSAccessKeyID:     []byte("minio"),
			unitAWSSecretAccessKey: []byte("secret"),
		},
	}))
	mustNoErr(t, cl.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dr-kms-key", Namespace: unitNamespace},
		Data:       map[string][]byte{"key.pem": []byte("emergency-key")},
	}))

	// Create DR-enabled instance with missing second emergency Secret (DR-3) -> DisasterRecoveryReady=False.
	targetRPO := int64(300)
	targetRTO := int64(600)
	drKey := types.NamespacedName{Name: "dr-primary", Namespace: unitNamespace}
	drInst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: drKey.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			Backup: &databasev1alpha1.TerzoBackupArchiveSpec{
				ArchiveStore: &databasev1alpha1.TerzoObjectStoreSpec{
					URL:                   "s3://dr-bucket/primary",
					Endpoint:              unitMinioEndpoint,
					CredentialsSecretName: testDRS3Creds,
					AllowHTTP:             true,
				},
			},
			DisasterRecovery: &databasev1alpha1.TerzoDisasterRecoverySpec{
				Enabled:              true,
				Posture:              databasev1alpha1.TerzoDRPosturePilotLight,
				DisasterScope:        databasev1alpha1.TerzoDRScopeSiteLoss,
				SiteName:             testDRRegion,
				SecondarySiteName:    "eu-west-1",
				TargetRPOSeconds:     &targetRPO,
				TargetRTOSeconds:     &targetRTO,
				DrillCadence:         databasev1alpha1.TerzoDRDrillCadenceQuarterly,
				EmergencySecretNames: []string{"dr-kms-key", "dr-missing-ca"},
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, drInst))
	mustReconcile(t, reconciler, drKey, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, drKey, drInst))
	if drInst.Status.DisasterRecovery == nil || drInst.Status.DisasterRecovery.EmergencyInputsVerified {
		t.Fatalf("expected EmergencyInputsVerified=false when dr-missing-ca is absent, got %+v", drInst.Status.DisasterRecovery)
	}
	drCond := apimeta.FindStatusCondition(drInst.Status.Conditions, databasev1alpha1.ConditionDisasterRecoveryReady)
	if drCond == nil || drCond.Status != metav1.ConditionFalse || drCond.Reason != reasonDRPrerequisiteMissing {
		t.Fatalf("expected DRPrerequisiteMissing condition, got %+v", drCond)
	}

	// Provide missing emergency secret and verify requestsForSecret maps it cleanly.
	caSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dr-missing-ca", Namespace: unitNamespace},
		Data:       map[string][]byte{"ca.crt": []byte("ca-pem")},
	}
	mustNoErr(t, cl.Create(ctx, caSec))
	if reqs := reconciler.requestsForSecret(ctx, caSec); len(reqs) != 1 || reqs[0].Name != drKey.Name {
		t.Fatalf("expected requestsForSecret to map DR emergency secret to %s, got %+v", drKey.Name, reqs)
	}

	assertDRFailoverRehearsalAndCutover(t, ctx, reconciler, drKey, drInst, &now)
}

func assertDRFailoverRehearsalAndCutover(
	t *testing.T,
	ctx context.Context,
	reconciler *TerzoReconciler,
	drKey types.NamespacedName,
	drInst *databasev1alpha1.Terzo,
	now *time.Time,
) {
	t.Helper()
	cl := reconciler.Client

	// Trigger non-disruptive DR rehearsal Job (DR-8): mounts ONLY EmptyDir (never live data PVC).
	drInst.Spec.DisasterRecovery.Failover = &databasev1alpha1.TerzoDRFailoverSpec{
		Mode:           databasev1alpha1.TerzoDRFailoverModeRehearsal,
		SourceSite:     testDRRegion,
		TargetDatabase: "drdb",
		TargetLatest:   true,
		InitiatedBy:    "sre",
		Reason:         "quarterly-drill",
	}
	drInst.Generation = 2
	mustNoErr(t, cl.Update(ctx, drInst))
	mustReconcile(t, reconciler, drKey, requeueProgressDelay)

	jobName := drFailoverJobName(drInst)
	jobKey := types.NamespacedName{Namespace: unitNamespace, Name: jobName}
	job := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, jobKey, job))
	for _, v := range job.Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			t.Fatalf("non-disruptive DR rehearsal Job must never mount live data PVC: %+v", v)
		}
	}
	cmdArgs := strings.Join(job.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(cmdArgs, "restore-pitr") || !strings.Contains(cmdArgs, "DRDB") {
		t.Fatalf("expected rehearsal Job to execute restore-pitr on DRDB, got %s", cmdArgs)
	}

	// Complete rehearsal Job and check observedRTOSeconds, drillStatus=current, DisasterRecoveryReady=True.
	start := metav1.NewTime(now.Add(-42 * time.Second))
	comp := metav1.NewTime(*now)
	job.Status.StartTime = &start
	job.Status.CompletionTime = &comp
	job.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, job))

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, drKey, sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))

	mustReconcile(t, reconciler, drKey, 0)
	mustNoErr(t, cl.Get(ctx, drKey, drInst))
	drs := drInst.Status.DisasterRecovery
	if drs.FailoverPhase != databasev1alpha1.TerzoDRFailoverPhaseVerified ||
		drs.DrillStatus != drDrillCurrent ||
		drs.ObservedRTOSeconds == nil || *drs.ObservedRTOSeconds != 42 ||
		!drs.EmergencyInputsVerified {
		t.Fatalf("unexpected verified DR status: %+v", drs)
	}
	drCond := apimeta.FindStatusCondition(drInst.Status.Conditions, databasev1alpha1.ConditionDisasterRecoveryReady)
	if drCond == nil || drCond.Status != metav1.ConditionTrue || drCond.Reason != reasonDRReady {
		t.Fatalf("expected DisasterRecoveryReady=True after rehearsal, got %+v", drCond)
	}

	// Advance clock past quarterly cadence (95 days) -> drillStatus=overdue & DRDrillOverdue.
	*now = now.Add(95 * 24 * time.Hour)
	mustReconcile(t, reconciler, drKey, 0)
	mustNoErr(t, cl.Get(ctx, drKey, drInst))
	if drInst.Status.DisasterRecovery.DrillStatus != drDrillOverdue {
		t.Fatalf("expected drillStatus=overdue after 95d, got %q", drInst.Status.DisasterRecovery.DrillStatus)
	}

	// Test RPO lag breach when archive LatestRecoverableTime is stale (DR-7).
	staleTime := now.Add(-20 * time.Minute).Format(time.RFC3339)
	eval := reconciler.evaluateDisasterRecovery(ctx, drInst, &databasev1alpha1.TerzoArchiveStatus{
		Enabled:               true,
		LatestRecoverableTime: staleTime,
	}, drFailoverObservation{phase: databasev1alpha1.TerzoDRFailoverPhaseIdle}, *now)
	if eval.rpoHealthy || eval.rpoReason != reasonDRRPOBreached || eval.status.ObservedRPOSeconds == nil || *eval.status.ObservedRPOSeconds < 1200 {
		t.Fatalf("expected DRRPOBreached for 20m stale archive vs 300s target, got %+v", eval)
	}

	// Cutover safety: running target refuses direct PVC overwrite (Validating); suspended target spawns dr-cutover Job (DR-4..DR-6).
	drInst.Spec.DisasterRecovery.Failover.Mode = databasev1alpha1.TerzoDRFailoverModeCutover
	drInst.Generation = 3
	mustNoErr(t, cl.Update(ctx, drInst))
	mustReconcile(t, reconciler, drKey, 0)
	mustNoErr(t, cl.Get(ctx, drKey, drInst))
	if drInst.Status.DisasterRecovery.FailoverPhase != databasev1alpha1.TerzoDRFailoverPhaseValidating {
		t.Fatalf("expected Validating while cutover target is not suspended, got %q", drInst.Status.DisasterRecovery.FailoverPhase)
	}

	drInst.Spec.Suspended = true
	drInst.Generation = 4
	mustNoErr(t, cl.Update(ctx, drInst))
	mustReconcile(t, reconciler, drKey, requeueProgressDelay)

	cutJobName := drFailoverJobName(drInst)
	cutJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: cutJobName}, cutJob))
	if findPVCClaimName(cutJob.Spec.Template.Spec.Volumes, dataVolumeName) != dataPVCName(drKey.Name) {
		t.Fatalf("expected cutover Job to mount %s", dataPVCName(drKey.Name))
	}

	// Simulate failure escalation (DR-9) then verify DRFailoverFailed.
	cutJob.Status.Failed = 1
	mustNoErr(t, cl.Status().Update(ctx, cutJob))
	mustReconcile(t, reconciler, drKey, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, drKey, drInst))
	if drInst.Status.DisasterRecovery.FailoverPhase != databasev1alpha1.TerzoDRFailoverPhaseFailed {
		t.Fatalf("expected Failed phase on cutover Job failure, got %q", drInst.Status.DisasterRecovery.FailoverPhase)
	}
	if !strings.Contains(drInst.Status.DisasterRecovery.LastFailoverMessage, "DR-9") {
		t.Fatalf("expected DR-9 escalation guidance in message, got %q", drInst.Status.DisasterRecovery.LastFailoverMessage)
	}
}
