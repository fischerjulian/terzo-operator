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
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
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
	unitBackupInstanceName  = "bkp-instance"
	unitRestoreInstanceName = "rst-instance"
	unitRestoreBackupName   = "rst-backup"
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
			&appsv1.StatefulSet{},
			&batchv1.Job{},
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

func TestControllerUnitSuite(t *testing.T) {
	t.Run("TerzoCreateSecretRotationAndReady", testUnitTerzoCreateAndSecretRotation)
	t.Run("TerzoStopAndStartInstance_UC_SSI", testUnitTerzoStopAndStart)
	t.Run("TerzoBackupAndDeleteWithRestoreGuard_UC_DBK", testUnitTerzoBackupAndDeleteGuard)
	t.Run("TerzoBackupFailureAndCleanupEdgeCases", testUnitTerzoBackupFailureAndCleanupEdgeCases)
	t.Run("TerzoRestoreLifecycle_UC_RST", testUnitTerzoRestoreLifecycle)
}

func testUnitTerzoCreateAndSecretRotation(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(50),
	}

	mustReconcile(t, reconciler, types.NamespacedName{Name: "missing", Namespace: unitNamespace}, 0)

	key := types.NamespacedName{Name: "unit-terzo", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			ImagePullPolicy: corev1.PullAlways,
			FlightPort:      50051,
			SecondoPort:     1234,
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
		Data:       map[string][]byte{"users.txt": {}},
	}
	mustNoErr(t, cl.Create(ctx, usersSecret))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)

	usersSecret.Data["users.txt"] = []byte("alice:hash")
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

	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	sts.Status.CurrentRevision = "rev-1"
	sts.Status.UpdateRevision = "rev-1"
	mustNoErr(t, cl.Status().Update(ctx, sts))
	mustReconcile(t, reconciler, key, 0)

	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady {
		t.Fatalf("expected Phase=Ready, got %s", instance.Status.Phase)
	}
}

func testUnitTerzoStopAndStart(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(50),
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
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))
	mustReconcile(t, reconciler, key, 0)

	// 1. Suspend while StatefulSet still reports Replicas=1 -> Progressing (Reason=Suspending).
	mustNoErr(t, cl.Get(ctx, key, instance))
	instance.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 0 {
		t.Fatalf("expected StatefulSet Spec.Replicas=0 when suspended, got %v", sts.Spec.Replicas)
	}
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseProgressing {
		t.Fatalf("expected Phase=Progressing while scaling down, got %s", instance.Status.Phase)
	}
	progCond := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionProgressing)
	if progCond == nil || progCond.Reason != "Suspending" {
		t.Fatalf("expected Progressing Reason=Suspending while scaling down, got %v", progCond)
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
}

func testUnitTerzoBackupAndDeleteGuard(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	reconciler := &TerzoBackupReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(50),
	}

	mustReconcile(t, reconciler, types.NamespacedName{Name: "missing-bkp", Namespace: unitNamespace}, 0)

	bkpKey := types.NamespacedName{Name: "guarded-backup", Namespace: unitNamespace}
	backup := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: bkpKey.Name, Namespace: bkpKey.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     unitBackupInstanceName,
			StorageClaimName: "bkp-pvc",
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
	mustReconcile(t, reconciler, bkpKey, 0)

	// Active TerzoRestore blocks deletion (DBK-2: BackupInUseByRestore).
	restore := &databasev1alpha1.TerzoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "active-restore", Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoRestoreSpec{
			InstanceName: unitBackupInstanceName,
			BackupName:   bkpKey.Name,
		},
		Status: databasev1alpha1.TerzoRestoreStatus{Phase: databasev1alpha1.TerzoRestorePhaseRunning},
	}
	mustNoErr(t, cl.Create(ctx, restore))
	if reqs := reconciler.requestsForRestore(ctx, restore); len(reqs) != 1 || reqs[0].NamespacedName != bkpKey {
		t.Fatalf("unexpected requestsForRestore: %v", reqs)
	}
	if reqs := reconciler.requestsForRestore(ctx, &corev1.Service{}); reqs != nil {
		t.Fatalf("expected nil requestsForRestore for non-TerzoRestore, got %v", reqs)
	}

	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	mustNoErr(t, cl.Delete(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	degCond := apimeta.FindStatusCondition(backup.Status.Conditions, databasev1alpha1.ConditionDegraded)
	if degCond == nil || degCond.Status != metav1.ConditionTrue || degCond.Reason != reasonBackupInUseByRestore {
		t.Fatalf("expected Degraded=True Reason=BackupInUseByRestore while restore is active, got %v", degCond)
	}

	// Complete restore -> cleanup Job runs and releases finalizer.
	restore.Status.Phase = databasev1alpha1.TerzoRestorePhaseSucceeded
	mustNoErr(t, cl.Status().Update(ctx, restore))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	cleanupJobKey := types.NamespacedName{Name: backupCleanupJobName(bkpKey.Name), Namespace: unitNamespace}
	cleanupJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, cleanupJobKey, cleanupJob))
	if gotCmd := cleanupJob.Spec.Template.Spec.Containers[0].Command; len(gotCmd) != 3 || gotCmd[2] != "rm -f /backup/guarded-backup.tar.gz" {
		t.Fatalf("unexpected cleanup Job command: %v", gotCmd)
	}

	cleanupJob.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, cleanupJob))
	mustReconcile(t, reconciler, bkpKey, 0)

	if err := cl.Get(ctx, bkpKey, &databasev1alpha1.TerzoBackup{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected TerzoBackup to be deleted after finalizer removal, got err=%v", err)
	}
}

func testUnitTerzoBackupFailureAndCleanupEdgeCases(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	reconciler := &TerzoBackupReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(50),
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
			StorageClaimName: "bkp-pvc",
			DeletionPolicy:   databasev1alpha1.TerzoBackupDeletionPolicyDelete,
		},
	}
	mustNoErr(t, cl.Create(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	// Toggle DeletionPolicy to Retain and back to Delete.
	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	backup.Spec.DeletionPolicy = databasev1alpha1.TerzoBackupDeletionPolicyRetain
	mustNoErr(t, cl.Update(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)
	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	if controllerutil.ContainsFinalizer(backup, backupCleanupFinalizer) {
		t.Fatalf("expected finalizer removed when DeletionPolicy=Retain")
	}
	backup.Spec.DeletionPolicy = databasev1alpha1.TerzoBackupDeletionPolicyDelete
	mustNoErr(t, cl.Update(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	// Mark backup Job failed -> Phase=Failed.
	bkpJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: backupJobName(bkpKey.Name), Namespace: unitNamespace}, bkpJob))
	bkpJob.Status.Failed = 1
	mustNoErr(t, cl.Status().Update(ctx, bkpJob))
	mustReconcile(t, reconciler, bkpKey, 0)

	// Delete source Terzo instance first, then delete backup and test failed cleanup Job.
	mustNoErr(t, cl.Delete(ctx, instance))
	mustNoErr(t, cl.Get(ctx, bkpKey, backup))
	mustNoErr(t, cl.Delete(ctx, backup))
	mustReconcile(t, reconciler, bkpKey, requeueProgressDelay)

	cleanupJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: backupCleanupJobName(bkpKey.Name), Namespace: unitNamespace}, cleanupJob))
	if cleanupJob.Spec.Template.Spec.Containers[0].Image != defaultCleanupImage {
		t.Fatalf("expected fallback cleanup image %s, got %s", defaultCleanupImage, cleanupJob.Spec.Template.Spec.Containers[0].Image)
	}
	cleanupJob.Status.Failed = 1
	mustNoErr(t, cl.Status().Update(ctx, cleanupJob))
	mustReconcile(t, reconciler, bkpKey, 0)
}

func testUnitTerzoRestoreLifecycle(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	reconciler := &TerzoRestoreReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(50),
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
		ObjectMeta: metav1.ObjectMeta{Name: unitRestoreBackupName, Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     unitRestoreInstanceName,
			StorageClaimName: "rst-pvc",
		},
		Status: databasev1alpha1.TerzoBackupStatus{
			Phase:        databasev1alpha1.TerzoBackupPhaseSucceeded,
			ArtifactPath: "/backup/rst-backup.tar.gz",
		},
	}
	mustNoErr(t, cl.Create(ctx, backup))
	mustReconcile(t, reconciler, rstKey, requeueProgressDelay)

	rstJob := &batchv1.Job{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: restoreJobName(rstKey.Name), Namespace: unitNamespace}, rstJob))
	rstJob.Status.Succeeded = 1
	mustNoErr(t, cl.Status().Update(ctx, rstJob))
	mustReconcile(t, reconciler, rstKey, 0)

	mustNoErr(t, cl.Get(ctx, rstKey, restore))
	if restore.Status.Phase != databasev1alpha1.TerzoRestorePhaseSucceeded || restore.Status.RestoredFrom != "/backup/rst-backup.tar.gz" {
		t.Fatalf("expected Succeeded TerzoRestore, got phase=%s from=%s", restore.Status.Phase, restore.Status.RestoredFrom)
	}

	// Failed restore Job transitions TerzoRestore to Failed.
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
	failJob.Status.Failed = 1
	mustNoErr(t, cl.Status().Update(ctx, failJob))
	mustReconcile(t, reconciler, failKey, 0)
	mustNoErr(t, cl.Get(ctx, failKey, failRestore))
	if failRestore.Status.Phase != databasev1alpha1.TerzoRestorePhaseFailed {
		t.Fatalf("expected Failed TerzoRestore, got %s", failRestore.Status.Phase)
	}
}
