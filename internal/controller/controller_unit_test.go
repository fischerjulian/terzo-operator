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
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	unitNamespace           = "default"
	unitTerzoImage          = "ghcr.io/fischerjulian/terzo:v1"
	unitTerzoImageV2        = "ghcr.io/fischerjulian/terzo:v2"
	unitRev1                = "rev-1"
	unitRev2                = "rev-2"
	unitBackupInstanceName  = "bkp-instance"
	unitBackupPVCName       = "bkp-pvc"
	unitRestoreInstanceName = "rst-instance"
	unitRestoreBackupName   = "rst-backup"
	unitMinioEndpoint       = "http://minio.default.svc:9000"
	unitAWSAccessKeyID      = "AWS_ACCESS_KEY_ID"
	unitAWSSecretAccessKey  = "AWS_SECRET_ACCESS_KEY"
)

func newUnitTestClient(t *testing.T) (client.Client, *runtime.Scheme) {
	t.Helper()
	s := runtime.NewScheme()
	mustNoErr(t, clientgoscheme.AddToScheme(s))
	mustNoErr(t, databasev1alpha1.AddToScheme(s))
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(
			&databasev1alpha1.Terzo{},
			&databasev1alpha1.TerzoBackup{},
			&databasev1alpha1.TerzoRestore{},
			&databasev1alpha1.TerzoBinding{},
			&databasev1alpha1.TerzoBackupSchedule{},
			&appsv1.StatefulSet{},
			&appsv1.Deployment{},
			&batchv1.Job{},
			&corev1.Pod{},
			&policyv1.PodDisruptionBudget{},
		).
		Build()
	return cl, s
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func mustReconcile(t *testing.T, r reconcile.Reconciler, key types.NamespacedName, wantRequeue time.Duration) {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	mustNoErr(t, err)
	if res.RequeueAfter != wantRequeue {
		t.Fatalf("reconcile %s: RequeueAfter = %v, want %v", key, res.RequeueAfter, wantRequeue)
	}
}

func drainEvents(recorder *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case ev := <-recorder.Events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func countEventsContaining(evts []string, substr string) int {
	count := 0
	for _, ev := range evts {
		if strings.Contains(ev, substr) {
			count++
		}
	}
	return count
}

func TestControllerUnitSuite(t *testing.T) {
	t.Run("TerzoCreateSecretRotationAndReady", testUnitTerzoCreateAndSecretRotation)
	t.Run("TerzoReadReplicasAndObjectStore", testUnitTerzoReadReplicasAndObjectStore)
	t.Run("TerzoStopAndStartInstance_UC_SSI", testUnitTerzoStopAndStart)
	t.Run("TerzoHAHTTPProber", testUnitHAHTTPProber)
	t.Run("TerzoHA3PodLifecycleFailoverAndUpgrade_UC_CHA", testUnitHA3PodLifecycleFailoverAndUpgrade)
	t.Run("TerzoHA2DataPlusWitnessSuspendAndValidation_UC_CHA", testUnitHA2DataPlusWitnessSuspendAndValidation)
	t.Run("TerzoElasticWorkersPool", testUnitTerzoElasticWorkers)
	t.Run("TerzoDRArchiveAndPITR_UC_PITR", testUnitTerzoDRArchiveAndPITR)
	t.Run("TerzoStudioLifecycleAndSecurity", testUnitTerzoStudioLifecycleAndSecurity)
	t.Run("TerzoStreamingFlagsAndValidation", testUnitTerzoStreamingFlagsAndValidation)
	t.Run("TerzoBackupAndDeleteWithRestoreGuard_UC_DBK", testUnitTerzoBackupAndDeleteGuard)
	t.Run("TerzoBackupFailureAndCleanupEdgeCases", testUnitTerzoBackupFailureAndCleanupEdgeCases)
	t.Run("TerzoRestoreLifecycle_UC_RST", testUnitTerzoRestoreLifecycle)
	t.Run("TerzoServiceBindingLifecycle_UC_CSB_DSB", testUnitTerzoServiceBindingLifecycle)
	t.Run("TerzoBindingVerifierAndRights", testUnitTerzoBindingVerifierAndRights)
	t.Run("CronScheduleParserAndTimezones_UC_SBK", testUnitCronScheduleParser)
	t.Run("TerzoBackupScheduleLifecycle_UC_SBK", testUnitTerzoBackupScheduleLifecycle)
	t.Run("TerzoBackupScheduleFreshnessAndPause_UC_SBK", testUnitTerzoBackupScheduleFreshnessAndPause)
	t.Run("MaintenanceWindowEvalAndValidation_UC_MWM", testUnitMaintenanceWindowEvalAndValidation)
	t.Run("MaintenanceWindowDeferralOverridesAndCoord_UC_MWM", testUnitMaintenanceWindowDeferralAndOverrides)
	t.Run("TerzoLifecyclePolicyDefaults_DS24", testUnitTerzoLifecyclePolicyDefaultsDS24)
	t.Run("TerzoDisasterRecovery_UC_DR", testUnitTerzoDisasterRecoveryUCDR)
	t.Run("TerzoForkCloneMigration_UC_FCM", testUnitTerzoForkCloneMigrationUCFCM)
}

func testUnitTerzoCreateAndSecretRotation(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	mustReconcile(t, reconciler, types.NamespacedName{Name: "missing", Namespace: unitNamespace}, 0)

	key := types.NamespacedName{Name: "unit-terzo", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			ImagePullPolicy: corev1.PullAlways,
			FlightPort:      50051,
			UsersSecretName: "unit-users",
			TLSSecretName:   "unit-tls",
			Service:         databasev1alpha1.TerzoServiceSpec{Type: corev1.ServiceTypeNodePort},
			Storage: databasev1alpha1.TerzoStorageSpec{
				Size:            resource.MustParse("20Gi"),
				RetentionPolicy: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)

	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseDegraded {
		t.Fatalf("expected Phase=Degraded on missing Secret, got %s", instance.Status.Phase)
	}

	usersSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "unit-users", Namespace: unitNamespace, UID: "uid-users"},
		Data:       map[string][]byte{usersSecretKey: {}},
	}
	mustNoErr(t, cl.Create(ctx, usersSecret))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)

	usersSecret.Data[usersSecretKey] = []byte("alice:hash")
	mustNoErr(t, cl.Update(ctx, usersSecret))
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "unit-tls", Namespace: unitNamespace, UID: "uid-tls"},
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("cert"),
			corev1.TLSPrivateKeyKey: []byte("key"),
		},
	}
	mustNoErr(t, cl.Create(ctx, tlsSecret))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	hash1 := sts.Spec.Template.Annotations[secretHashAnnotation]
	if len(hash1) != 64 {
		t.Fatalf("expected 64-char secret-hash annotation, got %q", hash1)
	}
	if reqs := reconciler.requestsForSecret(ctx, usersSecret); len(reqs) != 1 || reqs[0].NamespacedName != key {
		t.Fatalf("unexpected requestsForSecret: %v", reqs)
	}
	if reqs := reconciler.requestsForSecret(ctx, &corev1.Service{}); reqs != nil {
		t.Fatalf("expected nil requestsForSecret for non-Secret, got %v", reqs)
	}

	tlsSecret.Data[corev1.TLSCertKey] = []byte("cert-v2")
	mustNoErr(t, cl.Update(ctx, tlsSecret))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, key, sts))
	if hash2 := sts.Spec.Template.Annotations[secretHashAnnotation]; hash2 == hash1 {
		t.Fatalf("expected secret-hash to change after Secret rotation, remained %q", hash2)
	}

	_ = drainEvents(recorder)
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	sts.Status.CurrentRevision = unitRev1
	sts.Status.UpdateRevision = unitRev1
	mustNoErr(t, cl.Status().Update(ctx, sts))
	mustReconcile(t, reconciler, key, 0)

	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady {
		t.Fatalf("expected Phase=Ready, got %s", instance.Status.Phase)
	}
	if got := countEventsContaining(drainEvents(recorder), "Normal Ready"); got != 1 {
		t.Fatalf("expected 1 Ready event on transition, got %d", got)
	}
	mustReconcile(t, reconciler, key, 0)
	if got := countEventsContaining(drainEvents(recorder), "Ready"); got != 0 {
		t.Fatalf("expected 0 Ready events on steady-state reconcile, got %d", got)
	}
}

func testUnitTerzoStopAndStart(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	key := types.NamespacedName{Name: "stop-start-terzo", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec:       databasev1alpha1.TerzoSpec{Image: unitTerzoImage},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.PersistentVolumeClaimRetentionPolicy == nil ||
		sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Fatalf("expected WhenScaled=Retain on StatefulSet, got %v", sts.Spec.PersistentVolumeClaimRetentionPolicy)
	}
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))
	mustReconcile(t, reconciler, key, 0)
	_ = drainEvents(recorder)

	// 1. Suspend while StatefulSet still reports Replicas=1 -> Progressing (Reason=Suspending).
	mustNoErr(t, cl.Get(ctx, key, instance))
	instance.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 0 {
		t.Fatalf("expected StatefulSet Spec.Replicas=0 when suspended, got %v", sts.Spec.Replicas)
	}
	if sts.Spec.PersistentVolumeClaimRetentionPolicy == nil ||
		sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Fatalf("expected WhenScaled=Retain when suspended, got %v", sts.Spec.PersistentVolumeClaimRetentionPolicy)
	}
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseProgressing {
		t.Fatalf("expected Phase=Progressing while scaling down, got %s", instance.Status.Phase)
	}
	progCond := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionProgressing)
	if progCond == nil || progCond.Status != metav1.ConditionTrue || progCond.Reason != "Suspending" {
		t.Fatalf("expected Progressing=True Reason=Suspending while scaling down, got %v", progCond)
	}
	if got := countEventsContaining(drainEvents(recorder), reasonInstanceSuspended); got != 0 {
		t.Fatalf("expected 0 InstanceSuspended events while still scaling down, got %d", got)
	}

	// 2. StatefulSet reaches 0 replicas -> Phase=Suspended.
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 0
	sts.Status.ReadyReplicas = 0
	sts.Status.CurrentReplicas = 0
	mustNoErr(t, cl.Status().Update(ctx, sts))
	mustReconcile(t, reconciler, key, 0)

	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseSuspended || instance.Status.ReadyReplicas != 0 {
		t.Fatalf("expected Phase=Suspended and ReadyReplicas=0, got phase=%s ready=%d", instance.Status.Phase, instance.Status.ReadyReplicas)
	}
	availCond := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionAvailable)
	if availCond == nil || availCond.Status != metav1.ConditionFalse || availCond.Reason != reasonInstanceSuspended {
		t.Fatalf("expected Available=False Reason=InstanceSuspended, got %v", availCond)
	}
	progCond = apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionProgressing)
	if progCond == nil || progCond.Status != metav1.ConditionFalse || progCond.Reason != "Suspended" {
		t.Fatalf("expected Progressing=False Reason=Suspended, got %v", progCond)
	}
	degCond := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if degCond == nil || degCond.Status != metav1.ConditionFalse || degCond.Reason != reasonAsExpected {
		t.Fatalf("expected Degraded=False Reason=AsExpected, got %v", degCond)
	}
	if got := countEventsContaining(drainEvents(recorder), "Normal "+reasonInstanceSuspended); got != 1 {
		t.Fatalf("expected 1 Normal InstanceSuspended event on transition, got %d", got)
	}

	// Steady-state reconcile while already Suspended must not re-emit InstanceSuspended.
	mustReconcile(t, reconciler, key, 0)
	if got := countEventsContaining(drainEvents(recorder), reasonInstanceSuspended); got != 0 {
		t.Fatalf("expected 0 InstanceSuspended events on steady-state reconcile, got %d", got)
	}

	// 3. Resume -> scales back to 1 and converges to Ready.
	instance.Spec.Suspended = false
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 1 {
		t.Fatalf("expected StatefulSet Spec.Replicas=1 after resume, got %v", sts.Spec.Replicas)
	}
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))
	mustReconcile(t, reconciler, key, 0)

	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady {
		t.Fatalf("expected Phase=Ready after resume, got %s", instance.Status.Phase)
	}
	if got := countEventsContaining(drainEvents(recorder), "Normal Ready"); got != 1 {
		t.Fatalf("expected 1 Ready event on resume convergence, got %d", got)
	}
}

func testUnitTerzoBackupAndDeleteGuard(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoBackupReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	mustReconcile(t, reconciler, types.NamespacedName{Name: "missing-bkp", Namespace: unitNamespace}, 0)

	bkpKey := types.NamespacedName{Name: "guarded-backup", Namespace: unitNamespace}
	backup := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: bkpKey.Name, Namespace: bkpKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     unitBackupInstanceName,
			StorageClaimName: unitBackupPVCName,
			DeletionPolicy:   databasev1alpha1.TerzoBackupDeletionPolicyDelete,
		},
	}
	mustNoErr(t, cl.Create(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeuePrerequisiteDelay)

	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	if !controllerutil.ContainsFinalizer(backup, backupCleanupFinalizer) {
		t.Fatalf("expected finalizer %s when DeletionPolicy=Delete", backupCleanupFinalizer)
	}

	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: unitBackupInstanceName, Namespace: unitNamespace},
		Spec:       databasev1alpha1.TerzoSpec{Image: unitTerzoImage},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	bkpJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: backupJobName(bkpKey.Name), Namespace: unitNamespace}, bkpJob))
	bkpJob.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, bkpJob))
	_ = drainEvents(recorder)
	mustReconcile(t, reconciler, bkpKey, 0)
	if got := countEventsContaining(drainEvents(recorder), "Normal BackupSucceeded"); got != 1 {
		t.Fatalf("expected 1 BackupSucceeded event on transition, got %d", got)
	}
	mustReconcile(t, reconciler, bkpKey, 0)
	if got := countEventsContaining(drainEvents(recorder), "BackupSucceeded"); got != 0 {
		t.Fatalf("expected 0 BackupSucceeded events on steady-state reconcile, got %d", got)
	}

	// Non-blocking restores: a Running restore referencing a different backup and a Failed restore referencing guarded-backup.
	otherBackupRestore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "other-backup-restore", Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitBackupInstanceName,
			BackupName:   "other-backup",
		},
	}
	mustNoErr(t, cl.Create(ctx, otherBackupRestore))
	otherBackupRestore.Status.Phase = databasev1alpha1.TerzoRestorePhaseRunning
	mustNoErr(t, cl.Status().Update(ctx, otherBackupRestore))

	terminalFailedRestore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "terminal-failed-restore", Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitBackupInstanceName,
			BackupName:   bkpKey.Name,
		},
	}
	mustNoErr(t, cl.Create(ctx, terminalFailedRestore))
	terminalFailedRestore.Status.Phase = databasev1alpha1.TerzoRestorePhaseFailed
	mustNoErr(t, cl.Status().Update(ctx, terminalFailedRestore))

	// Active TerzoRestore blocks deletion (DBK-2: BackupInUseByRestore).
	restore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "active-restore", Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitBackupInstanceName,
			BackupName:   bkpKey.Name,
		},
	}
	mustNoErr(t, cl.Create(ctx, restore))
	restore.Status.Phase = databasev1alpha1.TerzoRestorePhaseRunning
	mustNoErr(t, cl.Status().Update(ctx, restore))
	if reqs := reconciler.requestsForRestore(ctx, restore); len(reqs) != 1 || reqs[0].NamespacedName != bkpKey {
		t.Fatalf("unexpected requestsForRestore: %v", reqs)
	}
	if reqs := reconciler.requestsForRestore(ctx, &corev1.Service{}); reqs != nil {
		t.Fatalf("expected nil requestsForRestore for non-TerzoRestore, got %v", reqs)
	}

	_ = drainEvents(recorder)
	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	mustNoErr(t, cl.Delete(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	degCond := apimeta.FindStatusCondition(backup.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if degCond == nil || degCond.Status != metav1.ConditionTrue || degCond.Reason != reasonBackupInUseByRestore {
		t.Fatalf("expected Degraded=True Reason=BackupInUseByRestore while restore is active, got %v", degCond)
	}
	if got := countEventsContaining(drainEvents(recorder), "Warning "+reasonBackupInUseByRestore); got != 1 {
		t.Fatalf("expected 1 Warning BackupInUseByRestore event when blocked, got %d", got)
	}
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)
	if got := countEventsContaining(drainEvents(recorder), reasonBackupInUseByRestore); got != 0 {
		t.Fatalf("expected 0 duplicate BackupInUseByRestore events while still blocked, got %d", got)
	}

	// Complete active-restore -> terminal Failed restore and other-backup Running restore do not block cleanup Job creation.
	restore.Status.Phase = databasev1alpha1.TerzoRestorePhaseSucceeded
	mustNoErr(t, cl.Status().Update(ctx, restore))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	cleanupJobKey := types.NamespacedName{Name: backupCleanupJobName(bkpKey.Name), Namespace: unitNamespace}
	cleanupJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, cleanupJobKey, cleanupJob))
	cleanupContainer := cleanupJob.Spec.Template.Spec.Containers[0]
	if gotCmd := cleanupContainer.Command; len(gotCmd) != 3 || gotCmd[2] != "rm -f /backup/guarded-backup.tar.gz" {
		t.Fatalf("unexpected cleanup Job command: %v", gotCmd)
	}
	if findVolumeMount(cleanupContainer.VolumeMounts, dataVolumeName) != nil {
		t.Fatalf("cleanup Job must not mount instance data volume, got mounts=%v", cleanupContainer.VolumeMounts)
	}
	if gotDataPVC := findPVCClaimName(cleanupJob.Spec.Template.Spec.Volumes, dataVolumeName); gotDataPVC != "" {
		t.Fatalf("cleanup Job must not reference instance data PVC, got %q", gotDataPVC)
	}
	bkpMount := findVolumeMount(cleanupContainer.VolumeMounts, backupVolumeName)
	if bkpMount == nil || bkpMount.MountPath != backupMountPath || bkpMount.ReadOnly {
		t.Fatalf("expected writable /backup mount on cleanup Job, got %v", bkpMount)
	}
	if gotBkpPVC := findPVCClaimName(cleanupJob.Spec.Template.Spec.Volumes, backupVolumeName); gotBkpPVC != unitBackupPVCName {
		t.Fatalf("expected backup PVC %s on cleanup Job, got %q", unitBackupPVCName, gotBkpPVC)
	}

	cleanupJob.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, cleanupJob))
	mustReconcile(t, reconciler, bkpKey, 0)

	if err := cl.Get(ctx, bkpKey, &databasev1alpha1.TerzoBackup{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected TerzoBackup to be deleted after finalizer removal, got err=%v", err)
	}

	// Retain policy also attaches backupCleanupFinalizer, blocks deletion while an active restore is running,
	// and releases the finalizer immediately without spawning a cleanup Job once the restore completes.
	retainKey := types.NamespacedName{Name: "retain-guarded-backup", Namespace: unitNamespace}
	retainBackup := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: retainKey.Name, Namespace: retainKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     unitBackupInstanceName,
			StorageClaimName: unitBackupPVCName,
			DeletionPolicy:   databasev1alpha1.TerzoBackupDeletionPolicyRetain,
		},
	}
	mustNoErr(t, cl.Create(ctx, retainBackup))
	mustReconcile(t, reconciler, retainKey, requeueProgressDelay)

	mustNoErr(t, cl.Get(ctx, retainKey, retainBackup))
	if !controllerutil.ContainsFinalizer(retainBackup, backupCleanupFinalizer) {
		t.Fatalf("expected finalizer %s even when DeletionPolicy=Retain", backupCleanupFinalizer)
	}

	retainBkpJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: backupJobName(retainKey.Name), Namespace: unitNamespace}, retainBkpJob))
	retainBkpJob.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, retainBkpJob))
	mustReconcile(t, reconciler, retainKey, 0)

	retainRestore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "retain-active-restore", Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitBackupInstanceName,
			BackupName:   retainKey.Name,
		},
	}
	mustNoErr(t, cl.Create(ctx, retainRestore))
	retainRestore.Status.Phase = databasev1alpha1.TerzoRestorePhaseRunning
	mustNoErr(t, cl.Status().Update(ctx, retainRestore))

	mustNoErr(t, cl.Get(ctx, retainKey, retainBackup))
	mustNoErr(t, cl.Delete(ctx, retainBackup))
	mustReconcile(t, reconciler, retainKey, requeueProgressDelay)

	mustNoErr(t, cl.Get(ctx, retainKey, retainBackup))
	retainDeg := apimeta.FindStatusCondition(retainBackup.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if retainDeg == nil || retainDeg.Status != metav1.ConditionTrue || retainDeg.Reason != reasonBackupInUseByRestore {
		t.Fatalf("expected Retain TerzoBackup deletion blocked by active restore, got %v", retainDeg)
	}

	retainRestore.Status.Phase = databasev1alpha1.TerzoRestorePhaseSucceeded
	mustNoErr(t, cl.Status().Update(ctx, retainRestore))
	mustReconcile(t, reconciler, retainKey, 0)

	if err := cl.Get(ctx, types.NamespacedName{Name: backupCleanupJobName(retainKey.Name), Namespace: unitNamespace}, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no cleanup Job under DeletionPolicy=Retain, got err=%v", err)
	}
	if err := cl.Get(ctx, retainKey, &databasev1alpha1.TerzoBackup{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Retain TerzoBackup to be deleted once active restore finished, got err=%v", err)
	}
}

func testUnitTerzoBackupFailureAndCleanupEdgeCases(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoBackupReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: unitBackupInstanceName, Namespace: unitNamespace},
		Spec:       databasev1alpha1.TerzoSpec{Image: unitTerzoImage},
	}
	mustNoErr(t, cl.Create(ctx, instance))

	bkpKey := types.NamespacedName{Name: "edge-backup", Namespace: unitNamespace}
	backup := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: bkpKey.Name, Namespace: bkpKey.Namespace},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     unitBackupInstanceName,
			StorageClaimName: unitBackupPVCName,
			DeletionPolicy:   databasev1alpha1.TerzoBackupDeletionPolicyDelete,
		},
	}
	mustNoErr(t, cl.Create(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	// Mark backup Job failed -> Phase=Failed and transition-only BackupFailed event.
	bkpJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: backupJobName(bkpKey.Name), Namespace: unitNamespace}, bkpJob))
	bkpJob.Status.Failed = 1
	mustNoErr(t, cl.Status().Update(ctx, bkpJob))
	_ = drainEvents(recorder)
	mustReconcile(t, reconciler, bkpKey, 0)
	if got := countEventsContaining(drainEvents(recorder), "Warning BackupFailed"); got != 1 {
		t.Fatalf("expected 1 BackupFailed event on transition, got %d", got)
	}
	mustReconcile(t, reconciler, bkpKey, 0)
	if got := countEventsContaining(drainEvents(recorder), "BackupFailed"); got != 0 {
		t.Fatalf("expected 0 BackupFailed events on steady-state reconcile, got %d", got)
	}

	// Delete source Terzo instance first, then delete backup and test failed cleanup Job requeue + Retain recovery.
	mustNoErr(t, cl.Delete(ctx, instance))
	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	mustNoErr(t, cl.Delete(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	cleanupJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: backupCleanupJobName(bkpKey.Name), Namespace: unitNamespace}, cleanupJob))
	if cleanupJob.Spec.Template.Spec.Containers[0].Image != defaultCleanupImage {
		t.Fatalf("expected fallback cleanup image %s, got %s", defaultCleanupImage, cleanupJob.Spec.Template.Spec.Containers[0].Image)
	}
	if findVolumeMount(cleanupJob.Spec.Template.Spec.Containers[0].VolumeMounts, dataVolumeName) != nil {
		t.Fatalf("expected no data volume mount on fallback cleanup Job")
	}

	_ = drainEvents(recorder)
	cleanupJob.Status.Failed = 1
	mustNoErr(t, cl.Status().Update(ctx, cleanupJob))
	mustReconcile(t, reconciler, bkpKey, requeuePrerequisiteDelay)

	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	if !controllerutil.ContainsFinalizer(backup, backupCleanupFinalizer) {
		t.Fatalf("expected finalizer retained when cleanup Job fails")
	}
	if backup.Status.Phase != databasev1alpha1.TerzoBackupPhaseFailed {
		t.Fatalf("expected Phase=Failed when cleanup Job fails, got %s", backup.Status.Phase)
	}
	if got := countEventsContaining(drainEvents(recorder), "Warning BackupCleanupFailed"); got != 1 {
		t.Fatalf("expected 1 BackupCleanupFailed event on transition, got %d", got)
	}
	mustReconcile(t, reconciler, bkpKey, requeuePrerequisiteDelay)
	if got := countEventsContaining(drainEvents(recorder), "BackupCleanupFailed"); got != 0 {
		t.Fatalf("expected 0 duplicate BackupCleanupFailed events on steady-state reconcile, got %d", got)
	}

	// Recovery path: patching spec.deletionPolicy=Retain releases finalizer and completes deletion.
	backup.Spec.DeletionPolicy = databasev1alpha1.TerzoBackupDeletionPolicyRetain
	mustNoErr(t, cl.Update(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, 0)
	if err := cl.Get(ctx, bkpKey, &databasev1alpha1.TerzoBackup{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected TerzoBackup to be deleted after patching DeletionPolicy=Retain, got err=%v", err)
	}
}

func testUnitTerzoRestoreLifecycle(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoRestoreReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	mustReconcile(t, reconciler, types.NamespacedName{Name: "missing-rst", Namespace: unitNamespace}, 0)

	rstKey := types.NamespacedName{Name: "unit-restore", Namespace: unitNamespace}
	restore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: rstKey.Name, Namespace: rstKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitRestoreInstanceName,
			BackupName:   unitRestoreBackupName,
		},
	}
	mustNoErr(t, cl.Create(ctx, restore))
	mustReconcile(t, reconciler, rstKey, requeuePrerequisiteDelay)

	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: unitRestoreInstanceName, Namespace: unitNamespace},
		Spec:       databasev1alpha1.TerzoSpec{Image: unitTerzoImage},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	mustReconcile(t, reconciler, rstKey, requeuePrerequisiteDelay)

	backup := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:       unitRestoreBackupName,
			Namespace:  unitNamespace,
			Finalizers: []string{backupCleanupFinalizer},
		},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     unitRestoreInstanceName,
			StorageClaimName: "rst-pvc",
		},
	}
	mustNoErr(t, cl.Create(ctx, backup))
	backup.Status.Phase = databasev1alpha1.TerzoBackupPhaseSucceeded
	backup.Status.ArtifactPath = "/backup/rst-backup.tar.gz"
	mustNoErr(t, cl.Status().Update(ctx, backup))
	mustReconcile(t, reconciler, rstKey, requeueProgressDelay)

	// Failed restore Job transitions TerzoRestore to Failed with transition-only RestoreFailed event.
	failKey := types.NamespacedName{Name: "failed-unit-restore", Namespace: unitNamespace}
	failRestore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: failKey.Name, Namespace: failKey.Namespace},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitRestoreInstanceName,
			BackupName:   unitRestoreBackupName,
		},
	}
	mustNoErr(t, cl.Create(ctx, failRestore))
	mustReconcile(t, reconciler, failKey, requeueProgressDelay)
	failJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: restoreJobName(failKey.Name), Namespace: unitNamespace}, failJob))
	if cmd := strings.Join(failJob.Spec.Template.Spec.Containers[0].Command, " "); !strings.Contains(cmd, "--no-overwrite-dir --no-same-owner --no-same-permissions -m -xzf") {
		t.Fatalf("expected non-root mountpoint-safe tar restore flags, got %q", cmd)
	}
	_ = drainEvents(recorder)
	failJob.Status.Failed = 1
	mustNoErr(t, cl.Status().Update(ctx, failJob))
	mustReconcile(t, reconciler, failKey, 0)
	mustNoErr(t, cl.Get(ctx, failKey, failRestore))
	if failRestore.Status.Phase != databasev1alpha1.TerzoRestorePhaseFailed {
		t.Fatalf("expected Failed TerzoRestore, got %s", failRestore.Status.Phase)
	}
	if got := countEventsContaining(drainEvents(recorder), "Warning RestoreFailed"); got != 1 {
		t.Fatalf("expected 1 RestoreFailed event on transition, got %d", got)
	}
	mustReconcile(t, reconciler, failKey, 0)
	if got := countEventsContaining(drainEvents(recorder), "RestoreFailed"); got != 0 {
		t.Fatalf("expected 0 duplicate RestoreFailed events on steady-state reconcile, got %d", got)
	}

	// Mark source backup as terminating while unit-restore's Job is already in flight:
	// 1) unit-restore's existing Job must still converge cleanly to Succeeded;
	// 2) a newly created TerzoRestore referencing the terminating backup must be rejected.
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: unitRestoreBackupName, Namespace: unitNamespace}, backup))
	mustNoErr(t, cl.Delete(ctx, backup))

	rstJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: restoreJobName(rstKey.Name), Namespace: unitNamespace}, rstJob))
	rstJob.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, rstJob))
	_ = drainEvents(recorder)
	mustReconcile(t, reconciler, rstKey, 0)

	mustNoErr(t, cl.Get(ctx, rstKey, restore))
	if restore.Status.Phase != databasev1alpha1.TerzoRestorePhaseSucceeded || restore.Status.RestoredFrom != "/backup/rst-backup.tar.gz" {
		t.Fatalf("expected Succeeded TerzoRestore even after source backup marked terminating, got phase=%s from=%s", restore.Status.Phase, restore.Status.RestoredFrom)
	}
	if got := countEventsContaining(drainEvents(recorder), "Normal RestoreSucceeded"); got != 1 {
		t.Fatalf("expected 1 RestoreSucceeded event on transition, got %d", got)
	}
	mustReconcile(t, reconciler, rstKey, 0)
	if got := countEventsContaining(drainEvents(recorder), "RestoreSucceeded"); got != 0 {
		t.Fatalf("expected 0 duplicate RestoreSucceeded events on steady-state reconcile, got %d", got)
	}

	termRstKey := types.NamespacedName{Name: "terminating-bkp-restore", Namespace: unitNamespace}
	termRestore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: termRstKey.Name, Namespace: termRstKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitRestoreInstanceName,
			BackupName:   unitRestoreBackupName,
		},
	}
	mustNoErr(t, cl.Create(ctx, termRestore))
	mustReconcile(t, reconciler, termRstKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, termRstKey, termRestore))
	if termRestore.Status.Phase != databasev1alpha1.TerzoRestorePhaseFailed {
		t.Fatalf("expected Failed TerzoRestore when source backup is terminating, got %s", termRestore.Status.Phase)
	}
	termDeg := apimeta.FindStatusCondition(termRestore.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if termDeg == nil || termDeg.Reason != reasonPrerequisiteMissing || !strings.Contains(termDeg.Message, "is terminating") {
		t.Fatalf("expected PrerequisiteMissing 'is terminating' condition, got %v", termDeg)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: restoreJobName(termRstKey.Name), Namespace: unitNamespace}, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no restore Job for terminating backup, got err=%v", err)
	}
}

func testUnitTerzoReadReplicasAndObjectStore(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	replicas := int32(2)
	syncMs := int64(100)
	key := types.NamespacedName{Name: "ro-terzo", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:        unitTerzoImage,
			ReadReplicas: &replicas,
		},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	// Missing spec.objectStore -> Degraded with PrerequisiteMissing
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseDegraded {
		t.Fatalf("expected Degraded when readReplicas > 0 without objectStore, got %s", instance.Status.Phase)
	}

	// Attach S3/MinIO objectStore + credentials secret + auth/TLS secrets
	s3Secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-creds", Namespace: unitNamespace, UID: "uid-s3"},
		Data:       map[string][]byte{unitAWSAccessKeyID: []byte("minio"), unitAWSSecretAccessKey: []byte("minio123")},
	}
	usersSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ro-users", Namespace: unitNamespace, UID: "uid-ro-users"},
		Data:       map[string][]byte{usersSecretKey: []byte("alice:hash")},
	}
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ro-tls", Namespace: unitNamespace, UID: "uid-ro-tls"},
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")},
	}
	mustNoErr(t, cl.Create(ctx, s3Secret))
	mustNoErr(t, cl.Create(ctx, usersSecret))
	mustNoErr(t, cl.Create(ctx, tlsSecret))

	instance.Spec.UsersSecretName = usersSecret.Name
	instance.Spec.TLSSecretName = tlsSecret.Name
	instance.Spec.ObjectStore = &databasev1alpha1.TerzoObjectStoreSpec{
		URL:                   "s3://terzo-data/prod",
		Endpoint:              unitMinioEndpoint,
		Region:                "us-east-1",
		CredentialsSecretName: s3Secret.Name,
		AllowHTTP:             true,
		ReplicaSyncMs:         &syncMs,
	}
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	// Verify secret watch maps S3 credentials secret back to instance
	if reqs := reconciler.requestsForSecret(ctx, s3Secret); len(reqs) != 1 || reqs[0].NamespacedName != key {
		t.Fatalf("expected requestsForSecret to match s3-creds, got %v", reqs)
	}

	// Verify primary StatefulSet has --role primary --object-store ... and NO --server
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	primaryArgs := strings.Join(sts.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(primaryArgs, "--role primary --object-store s3://terzo-data/prod") {
		t.Fatalf("unexpected primary args: %s", primaryArgs)
	}
	if strings.Contains(primaryArgs, "--server") {
		t.Fatalf("legacy --server flag must not be present: %s", primaryArgs)
	}

	// Verify read-replica Deployment and -ro Service exist with --role replica
	roKey := types.NamespacedName{Name: readReplicaName(instance), Namespace: unitNamespace}
	dep := &appsv1.Deployment{}
	mustNoErr(t, cl.Get(ctx, roKey, dep))
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 2 {
		t.Fatalf("expected 2 read replicas, got %v", dep.Spec.Replicas)
	}
	roArgs := strings.Join(dep.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(roArgs, "--role replica --object-store s3://terzo-data/prod") || !strings.Contains(roArgs, "--sync-ms 100") {
		t.Fatalf("unexpected read-replica args: %s", roArgs)
	}
	roSvc := &corev1.Service{}
	mustNoErr(t, cl.Get(ctx, roKey, roSvc))
	if len(roSvc.Spec.Ports) != 1 || roSvc.Spec.Ports[0].Name != "flight" {
		t.Fatalf("expected single flight port on -ro Service, got %+v", roSvc.Spec.Ports)
	}

	// Simulate primary + read replicas becoming ready
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))
	dep.Status.ReadyReplicas = 2
	mustNoErr(t, cl.Status().Update(ctx, dep))
	mustReconcile(t, reconciler, key, 0)

	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.ReadEndpoint != "grpc+tls://ro-terzo-ro.default.svc:50051" || instance.Status.ReadyReadReplicas != 2 {
		t.Fatalf("unexpected read-replica status: endpoint=%q ready=%d", instance.Status.ReadEndpoint, instance.Status.ReadyReadReplicas)
	}

	// Suspend scales both primary and read replicas to 0
	instance.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, roKey, dep))
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatalf("expected read replicas scaled to 0 when suspended, got %v", dep.Spec.Replicas)
	}

	// Online MVCC redb backup command when DatabaseName is specified
	bkpReconciler := &TerzoBackupReconciler{Client: cl, Scheme: scheme, Recorder: recorder}
	onlineBkp := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "online-snap", Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     instance.Name,
			StorageClaimName: unitBackupPVCName,
			DatabaseName:     "berlintest",
		},
	}
	job := bkpReconciler.desiredBackupJob(onlineBkp, instance)
	cmd := strings.Join(job.Spec.Template.Spec.Containers[0].Command, " ")
	if !strings.Contains(cmd, "cp -R /var/lib/terzo/BERLINTEST /tmp/src/BERLINTEST") {
		t.Fatalf("expected online backup to stage read-only copy into /tmp/src, got %s", cmd)
	}
	if !strings.Contains(cmd, "backup database to '/tmp/stage/BERLINTEST/data.redb'") {
		t.Fatalf("expected online backup database command targeting BERLINTEST/data.redb, got %s", cmd)
	}
	if !strings.Contains(cmd, "test -s /tmp/stage/BERLINTEST/data.redb") {
		t.Fatalf("expected non-empty snapshot verification guard, got %s", cmd)
	}
	if !strings.Contains(cmd, "tar -czf /backup/online-snap.tar.gz -C /tmp/stage BERLINTEST") {
		t.Fatalf("expected online backup archive command packaging BERLINTEST, got %s", cmd)
	}
	for _, vm := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		if vm.Name == dataVolumeName && !vm.ReadOnly {
			t.Fatalf("expected read-only data volume mount when staging MVCC snapshot into /tmp/src")
		}
	}
	// Filesystem backup without DatabaseName keeps read-only data mount
	fsBkp := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "fs-snap", Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     instance.Name,
			StorageClaimName: unitBackupPVCName,
		},
	}
	fsJob := bkpReconciler.desiredBackupJob(fsBkp, instance)
	for _, vm := range fsJob.Spec.Template.Spec.Containers[0].VolumeMounts {
		if vm.Name == dataVolumeName && !vm.ReadOnly {
			t.Fatalf("expected read-only data volume mount for filesystem tar backup")
		}
	}
}
