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
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	unitDRArchiveURL = "s3://terzo-dr/archive"
	unitDRDBName     = "DRGEO"
	unitPITRTime     = "2026-12-02T10:15:30Z"
)

func testUnitTerzoDRArchiveAndPITR(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	prober := newFakeHARoleProber()
	recorder := events.NewFakeRecorder(64)
	reconciler := &TerzoReconciler{Client: cl, Scheme: scheme, Recorder: recorder, HAProber: prober}
	backupReconciler := &TerzoBackupReconciler{Client: cl, Scheme: scheme, Recorder: recorder}
	restoreReconciler := &TerzoRestoreReconciler{Client: cl, Scheme: scheme, Recorder: recorder}

	key, s3Secret := seedUnitDRArchiveHAInstance(t, ctx, cl)

	// Reconcile HA cluster with DR archiveStore configured -> verify CLI flags, env vars, and secret watch.
	mustReconcile(t, reconciler, key, requeueHAPollDelay)
	if reqs := reconciler.requestsForSecret(ctx, s3Secret); len(reqs) != 1 || reqs[0].NamespacedName != key {
		t.Fatalf("expected requestsForSecret to match archive credentials secret, got %v", reqs)
	}
	assertUnitDRArchiveFlagsAndStatus(t, ctx, cl, reconciler, prober, key)

	// Exercise off-cluster DR TerzoBackup (prerequisite validation, Job creation, Succeeded, Delete).
	assertUnitDRBackupLifecycle(t, ctx, cl, backupReconciler, key, s3Secret.Name)

	// Exercise UC-PITR TerzoRestore (invalid targets, InstanceNotSuspended guard, suspended PITR by time/lsn/latest).
	assertUnitPITRRestoreLifecycle(t, ctx, cl, restoreReconciler, key, s3Secret.Name)
}

func seedUnitDRArchiveHAInstance(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
) (types.NamespacedName, *corev1.Secret) {
	t.Helper()
	s3Secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dr-s3-creds", Namespace: unitNamespace, UID: "uid-dr-s3"},
		Data:       map[string][]byte{unitAWSAccessKeyID: []byte("ak"), unitAWSSecretAccessKey: []byte("sk")},
	}
	mustNoErr(t, cl.Create(ctx, s3Secret))

	intervalMs := int64(2500)
	baseInterval := int64(43200)
	retention := int32(14)
	allowPrimary := false
	key := types.NamespacedName{Name: "ha-pitr", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			HighAvailability: &databasev1alpha1.TerzoHighAvailabilitySpec{
				Enabled:  true,
				Replicas: 3,
			},
			Backup: &databasev1alpha1.TerzoBackupArchiveSpec{
				ArchiveStore: &databasev1alpha1.TerzoObjectStoreSpec{
					URL:                   unitDRArchiveURL,
					Endpoint:              unitMinioEndpoint,
					Region:                "eu-central-1",
					CredentialsSecretName: s3Secret.Name,
					AllowHTTP:             true,
				},
				ArchiveIntervalMs:      &intervalMs,
				BaseBackupIntervalSecs: &baseInterval,
				RetentionBackups:       &retention,
				StandbyOnly:            &allowPrimary,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	return key, s3Secret
}

func assertUnitDRArchiveFlagsAndStatus(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
	reconciler *TerzoReconciler,
	prober *fakeHARoleProber,
	key types.NamespacedName,
) {
	t.Helper()
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	c := sts.Spec.Template.Spec.Containers[0]
	joinedArgs := strings.Join(c.Args, " ")
	for _, want := range []string{
		"--archive-store " + unitDRArchiveURL,
		"--archive-interval-ms 2500",
		"--base-backup-interval-secs 43200",
		"--archive-retention-backups 14",
		"--archive-allow-primary",
	} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("expected HA data script to contain %q, got: %s", want, joinedArgs)
		}
	}
	if len(c.EnvFrom) == 0 || c.EnvFrom[0].SecretRef == nil || c.EnvFrom[0].SecretRef.Name != "dr-s3-creds" {
		t.Fatalf("expected archive credentials secret in envFrom, got %+v", c.EnvFrom)
	}

	// Simulate 3 HA Pods with Standby reporting live archive window via GET /role -> status.archive populated.
	for i := 0; i < 3; i++ {
		podName := fmt.Sprintf("%s-%d", key.Name, i)
		pod := makeHADataPod(key.Name, podName, fmt.Sprintf("10.30.0.%d", i+1), unitRev1, true)
		mustNoErr(t, cl.Create(ctx, pod))
	}
	earliestMs := int64(1796200000000)
	latestMs := int64(1796206530000)
	prober.probes["10.30.0.1"] = &HARoleProbe{NodeID: 1, Role: rolePrimaryValue, Epoch: 1, Ready: true}
	prober.probes["10.30.0.2"] = &HARoleProbe{NodeID: 2, Role: roleStandbyValue, Epoch: 1, Ready: true}
	prober.probes["10.30.0.3"] = &HARoleProbe{
		NodeID: 3, Role: roleStandbyValue, Epoch: 1, Ready: true,
		Archive: &HAArchiveProbe{
			Enabled:                 true,
			ArchivingHere:           true,
			ArchivedLSN:             42,
			LastBaseBackupID:        "bkp_001",
			LastBaseBackupLSN:       20,
			EarliestRecoverableTsMs: &earliestMs,
			LatestRecoverableTsMs:   &latestMs,
		},
	}
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 3
	sts.Status.ReadyReplicas = 3
	sts.Status.UpdatedReplicas = 3
	mustNoErr(t, cl.Status().Update(ctx, sts))
	mustReconcile(t, reconciler, key, requeueHAPollDelay)

	cur := &databasev1alpha1.Terzo{}
	mustNoErr(t, cl.Get(ctx, key, cur))
	if cur.Status.Archive == nil || !cur.Status.Archive.Enabled || cur.Status.Archive.ArchivedLSN != 42 ||
		cur.Status.Archive.LastBaseBackupID != "bkp_001" ||
		cur.Status.Archive.EarliestRecoverableTime == "" || cur.Status.Archive.LatestRecoverableTime == "" {
		t.Fatalf("expected live status.archive from Standby /role probe, got %+v", cur.Status.Archive)
	}
}

func assertUnitDRBackupLifecycle(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
	backupReconciler *TerzoBackupReconciler,
	instanceKey types.NamespacedName,
	s3SecretName string,
) {
	t.Helper()
	// Missing databaseName on DR objectStore backup fails fast with PrerequisiteMissing.
	badKey := types.NamespacedName{Name: "dr-bkp-bad", Namespace: unitNamespace}
	badBkp := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: badKey.Name, Namespace: badKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName: instanceKey.Name,
			ObjectStore:  &databasev1alpha1.TerzoObjectStoreSpec{URL: unitDRArchiveURL},
		},
	}
	mustNoErr(t, cl.Create(ctx, badBkp))
	mustReconcile(t, backupReconciler, badKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, badKey, badBkp))
	if badBkp.Status.Phase != databasev1alpha1.TerzoBackupPhaseFailed {
		t.Fatalf("expected missing databaseName DR backup to fail, got %s", badBkp.Status.Phase)
	}

	// Valid off-cluster DR backup spawns restricted `terzo dr-backup` Job and succeeds cleanly.
	bkpKey := types.NamespacedName{Name: "dr-bkp-ok", Namespace: unitNamespace}
	bkp := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: bkpKey.Name, Namespace: bkpKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName: instanceKey.Name,
			DatabaseName: unitDRDBName,
			ObjectStore: &databasev1alpha1.TerzoObjectStoreSpec{
				URL:                   unitDRArchiveURL,
				Endpoint:              unitMinioEndpoint,
				CredentialsSecretName: s3SecretName,
				AllowHTTP:             true,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, bkp))
	mustReconcile(t, backupReconciler, bkpKey, requeueProgressDelay)

	job := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: backupJobName(bkp.Name)}, job))
	c := job.Spec.Template.Spec.Containers[0]
	args := strings.Join(c.Args, " ")
	if !strings.Contains(args, "dr-backup") || !strings.Contains(args, "/tmp/dr-snap") || !strings.Contains(args, unitDRArchiveURL) {
		t.Fatalf("unexpected DR backup Job args: %s", args)
	}
	if len(c.VolumeMounts) == 0 || !c.VolumeMounts[0].ReadOnly {
		t.Fatalf("expected DR backup Job data mount to stay ReadOnly=true, got %+v", c.VolumeMounts)
	}
	job.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, job))
	mustReconcile(t, backupReconciler, bkpKey, 0)

	mustNoErr(t, cl.Get(ctx, bkpKey, bkp))
	if bkp.Status.Phase != databasev1alpha1.TerzoBackupPhaseSucceeded ||
		bkp.Status.ArtifactPath != unitDRArchiveURL+"/"+unitDRDBName {
		t.Fatalf("expected Succeeded DR backup with artifactPath, got phase=%s path=%s", bkp.Status.Phase, bkp.Status.ArtifactPath)
	}

	// Delete DR backup releases finalizer without requiring a PVC cleanup Job.
	mustNoErr(t, cl.Delete(ctx, bkp))
	mustReconcile(t, backupReconciler, bkpKey, 0)
}

func assertUnitPITRRestoreLifecycle(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
	restoreReconciler *TerzoRestoreReconciler,
	instanceKey types.NamespacedName,
	s3SecretName string,
) {
	t.Helper()
	// 1. Invalid RFC 3339 targetTime fails fast with PrerequisiteMissing (PITR-1 / PITR-9).
	invalidKey := types.NamespacedName{Name: "pitr-invalid-ts", Namespace: unitNamespace}
	invalidRst := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: invalidKey.Name, Namespace: invalidKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: instanceKey.Name,
			PointInTime:  &databasev1alpha1.TerzoPointInTimeSpec{DatabaseName: unitDRDBName, TargetTime: "not-rfc3339"},
		},
	}
	mustNoErr(t, cl.Create(ctx, invalidRst))
	mustReconcile(t, restoreReconciler, invalidKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, invalidKey, invalidRst))
	if invalidRst.Status.Phase != databasev1alpha1.TerzoRestorePhaseFailed {
		t.Fatalf("expected invalid timestamp PITR restore to fail, got %s", invalidRst.Status.Phase)
	}

	// 2. Non-suspended target instance is rejected with Reason=InstanceNotSuspended (PITR-5).
	pitrKey := types.NamespacedName{Name: "pitr-by-time", Namespace: unitNamespace}
	pitrRst := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: pitrKey.Name, Namespace: pitrKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: instanceKey.Name,
			PointInTime:  &databasev1alpha1.TerzoPointInTimeSpec{DatabaseName: unitDRDBName, TargetTime: unitPITRTime},
		},
	}
	mustNoErr(t, cl.Create(ctx, pitrRst))
	mustReconcile(t, restoreReconciler, pitrKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, pitrKey, pitrRst))
	degraded := apimeta.FindStatusCondition(pitrRst.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if degraded == nil || degraded.Reason != reasonInstanceNotSuspended {
		t.Fatalf("expected Reason=%s on unsuspended PITR target, got %+v", reasonInstanceNotSuspended, degraded)
	}

	// 3. Suspend target instance -> PITR spawns restricted `terzo restore-pitr` Job and converges (PITR-6 / PITR-8).
	inst := &databasev1alpha1.Terzo{}
	mustNoErr(t, cl.Get(ctx, instanceKey, inst))
	inst.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, inst))

	mustReconcile(t, restoreReconciler, pitrKey, requeueProgressDelay)
	job := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: restoreJobName(pitrRst.Name)}, job))
	args := strings.Join(job.Spec.Template.Spec.Containers[0].Args, " ")
	for _, want := range []string{
		"restore-pitr",
		"--archive-store " + unitDRArchiveURL,
		"--db " + unitDRDBName,
		"--target-dir /var/lib/terzo",
		"--target-time " + unitPITRTime,
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("expected PITR restore Job args to contain %q, got %s", want, args)
		}
	}
	if len(job.Spec.Template.Spec.Containers[0].EnvFrom) == 0 ||
		job.Spec.Template.Spec.Containers[0].EnvFrom[0].SecretRef.Name != s3SecretName {
		t.Fatalf("expected PITR Job to inherit credentials secret %s", s3SecretName)
	}

	job.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, job))
	mustReconcile(t, restoreReconciler, pitrKey, 0)

	mustNoErr(t, cl.Get(ctx, pitrKey, pitrRst))
	if pitrRst.Status.Phase != databasev1alpha1.TerzoRestorePhaseSucceeded ||
		pitrRst.Status.RecoveryPoint != "time="+unitPITRTime ||
		pitrRst.Status.TargetDatabase != unitDRDBName {
		t.Fatalf("unexpected PITR restore status: %+v", pitrRst.Status)
	}

	// 4. Exercise targetLsn & targetLatest target parsers cleanly.
	lsn := int64(42)
	lsnKey := types.NamespacedName{Name: "pitr-by-lsn", Namespace: unitNamespace}
	lsnRst := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: lsnKey.Name, Namespace: lsnKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: instanceKey.Name,
			PointInTime:  &databasev1alpha1.TerzoPointInTimeSpec{DatabaseName: unitDRDBName, TargetLSN: &lsn},
		},
	}
	mustNoErr(t, cl.Create(ctx, lsnRst))
	mustReconcile(t, restoreReconciler, lsnKey, requeueProgressDelay)
	lsnJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: restoreJobName(lsnRst.Name)}, lsnJob))
	if !strings.Contains(strings.Join(lsnJob.Spec.Template.Spec.Containers[0].Args, " "), "--target-lsn 42") {
		t.Fatalf("expected --target-lsn 42 in Job args: %v", lsnJob.Spec.Template.Spec.Containers[0].Args)
	}

	latestKey := types.NamespacedName{Name: "pitr-latest", Namespace: unitNamespace}
	latestRst := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: latestKey.Name, Namespace: latestKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: instanceKey.Name,
			PointInTime:  &databasev1alpha1.TerzoPointInTimeSpec{DatabaseName: unitDRDBName, TargetLatest: true},
		},
	}
	mustNoErr(t, cl.Create(ctx, latestRst))
	mustReconcile(t, restoreReconciler, latestKey, requeueProgressDelay)
	latestJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: restoreJobName(latestRst.Name)}, latestJob))
	if !strings.Contains(strings.Join(latestJob.Spec.Template.Spec.Containers[0].Args, " "), "--target-latest") {
		t.Fatalf("expected --target-latest in Job args: %v", latestJob.Spec.Template.Spec.Containers[0].Args)
	}
}
