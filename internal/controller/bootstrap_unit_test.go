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
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	testFCMSourceName = "fcm-src"
	testFCMBackupName = "fcm-src-bkp"
	testFCMTLSSecret  = "fcm-tls"
	testFCMUsersSec   = "fcm-users"
	testFCMS3Secret   = "fcm-s3-creds"
	testFCMForkName   = "fcm-fork"
	testFCMMigName    = "fcm-migrate"
)

func testUnitTerzoForkCloneMigrationUCFCM(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)

	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Now:      func() time.Time { return now },
	}

	// Seed Secrets, source Terzo, and succeeded PVC TerzoBackup.
	mustNoErr(t, cl.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testFCMTLSSecret, Namespace: unitNamespace},
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")},
	}))
	mustNoErr(t, cl.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testFCMUsersSec, Namespace: unitNamespace},
		Data:       map[string][]byte{usersSecretKey: []byte("alice:hash:all\n")},
	}))
	mustNoErr(t, cl.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testFCMS3Secret, Namespace: unitNamespace},
		Data:       map[string][]byte{unitAWSAccessKeyID: []byte("ak"), unitAWSSecretAccessKey: []byte("sk")},
	}))

	src := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: testFCMSourceName, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			TLSSecretName:   testFCMTLSSecret,
			UsersSecretName: testFCMUsersSec,
			Backup: &databasev1alpha1.TerzoBackupArchiveSpec{
				ArchiveStore: &databasev1alpha1.TerzoObjectStoreSpec{
					URL:                   "s3://fcm-bucket/src",
					Endpoint:              unitMinioEndpoint,
					CredentialsSecretName: testFCMS3Secret,
					AllowHTTP:             true,
				},
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, src))

	bkp := &databasev1alpha1.TerzoBackup{
		ObjectMeta: metav1.ObjectMeta{Name: testFCMBackupName, Namespace: unitNamespace},
		Spec: databasev1alpha1.TerzoBackupSpec{
			InstanceName:     testFCMSourceName,
			StorageClaimName: unitBackupPVCName,
		},
	}
	mustNoErr(t, cl.Create(ctx, bkp))
	bkp.Status.Phase = databasev1alpha1.TerzoBackupPhaseSucceeded
	bkp.Status.ArtifactPath = backupArtifactPath(testFCMBackupName)
	mustNoErr(t, cl.Status().Update(ctx, bkp))

	assertFCMValidationAndCompatibility(t, ctx, reconciler)
	assertFCMBranchForkLifecycle(t, ctx, reconciler, bkp)
	assertFCMMigrationCutoverLifecycle(t, ctx, reconciler)
}

func assertFCMValidationAndCompatibility(t *testing.T, ctx context.Context, reconciler *TerzoReconciler) {
	t.Helper()
	cl := reconciler.Client

	// FCM-1/FCM-2: posture=cutover on branch-fork is rejected with InvalidBootstrapSpec.
	badKey := types.NamespacedName{Name: "fcm-bad-posture", Namespace: unitNamespace}
	bad := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: badKey.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			BootstrapFrom: &databasev1alpha1.TerzoBootstrapFromSpec{
				Mode:         databasev1alpha1.TerzoBootstrapModeBranchFork,
				Posture:      databasev1alpha1.TerzoBootstrapPostureCutover,
				TransferPath: databasev1alpha1.TerzoBootstrapTransferBackupPVC,
				BackupName:   testFCMBackupName,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, bad))
	mustReconcile(t, reconciler, badKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, badKey, bad))
	bootCond := apimeta.FindStatusCondition(bad.Status.Conditions, databasev1alpha1.ConditionBootstrapReady)
	if bootCond == nil || bootCond.Reason != reasonInvalidBootstrapSpec {
		t.Fatalf("expected InvalidBootstrapSpec for branch-fork+cutover, got %+v", bootCond)
	}

	// FCM-3: cross-version mismatch and security downgrade are blocked until explicitly authorized.
	compatKey := types.NamespacedName{Name: "fcm-compat", Namespace: unitNamespace}
	compat := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: compatKey.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImageV2,
			BootstrapFrom: &databasev1alpha1.TerzoBootstrapFromSpec{
				Mode:               databasev1alpha1.TerzoBootstrapModeTestClone,
				TransferPath:       databasev1alpha1.TerzoBootstrapTransferBackupPVC,
				SourceInstanceName: testFCMSourceName,
				BackupName:         testFCMBackupName,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, compat))
	mustReconcile(t, reconciler, compatKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, compatKey, compat))
	bootCond = apimeta.FindStatusCondition(compat.Status.Conditions, databasev1alpha1.ConditionBootstrapReady)
	if bootCond == nil || bootCond.Reason != reasonBootstrapBlocked || !strings.Contains(bootCond.Message, "allowCrossVersion") {
		t.Fatalf("expected cross-version compatibility block, got %+v", bootCond)
	}

	compat.Spec.BootstrapFrom.AllowCrossVersion = true
	compat.Generation = 2
	mustNoErr(t, cl.Update(ctx, compat))
	mustReconcile(t, reconciler, compatKey, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, compatKey, compat))
	bootCond = apimeta.FindStatusCondition(compat.Status.Conditions, databasev1alpha1.ConditionBootstrapReady)
	if bootCond == nil || bootCond.Reason != reasonBootstrapBlocked || !strings.Contains(bootCond.Message, "allowSecurityDowngrade") {
		t.Fatalf("expected security downgrade compatibility block, got %+v", bootCond)
	}
}

func assertFCMBranchForkLifecycle(
	t *testing.T,
	ctx context.Context,
	reconciler *TerzoReconciler,
	bkp *databasev1alpha1.TerzoBackup,
) {
	t.Helper()
	cl := reconciler.Client

	forkKey := types.NamespacedName{Name: testFCMForkName, Namespace: unitNamespace}
	fork := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: forkKey.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			TLSSecretName:   testFCMTLSSecret,
			UsersSecretName: testFCMUsersSec,
			BootstrapFrom: &databasev1alpha1.TerzoBootstrapFromSpec{
				Mode:               databasev1alpha1.TerzoBootstrapModeBranchFork,
				Posture:            databasev1alpha1.TerzoBootstrapPostureSideBySide,
				TransferPath:       databasev1alpha1.TerzoBootstrapTransferBackupPVC,
				SourceInstanceName: testFCMSourceName,
				BackupName:         testFCMBackupName,
				InitiatedBy:        "dev",
				Reason:             "experiment-branch",
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, fork))
	mustReconcile(t, reconciler, forkKey, requeueProgressDelay)

	// Verify Restricted PSA initContainer mounts backup PVC RO and data PVC RW.
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, forkKey, sts))
	if len(sts.Spec.Template.Spec.InitContainers) != 1 || sts.Spec.Template.Spec.InitContainers[0].Name != bootstrapInitContainerName {
		t.Fatalf("expected bootstrap initContainer, got %+v", sts.Spec.Template.Spec.InitContainers)
	}
	ic := sts.Spec.Template.Spec.InitContainers[0]
	if ic.SecurityContext == nil || !*ic.SecurityContext.ReadOnlyRootFilesystem || !*ic.SecurityContext.RunAsNonRoot {
		t.Fatalf("bootstrap initContainer must satisfy Restricted PSA: %+v", ic.SecurityContext)
	}
	if findPVCClaimName(sts.Spec.Template.Spec.Volumes, bootstrapBackupVolumeName) != unitBackupPVCName {
		t.Fatalf("expected bootstrap-backup PVC %s mounted", unitBackupPVCName)
	}

	// Simulate failed initContainer -> BootstrapFailed (FCM-9).
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testFCMForkName + "-0", Namespace: unitNamespace},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: bootstrapInitContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Reason: "Error", Message: "corrupt tar"},
				},
			}},
		},
	}
	mustNoErr(t, cl.Create(ctx, pod))
	mustReconcile(t, reconciler, forkKey, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, forkKey, fork))
	if fork.Status.Bootstrap == nil || fork.Status.Bootstrap.Phase != databasev1alpha1.TerzoBootstrapPhaseFailed {
		t.Fatalf("expected BootstrapFailed on non-zero initContainer exit, got %+v", fork.Status.Bootstrap)
	}

	// Succeed initContainer + mark StatefulSet Ready -> Verified + DataMaterialized latched.
	pod.Status.InitContainerStatuses[0].State.Terminated.ExitCode = 0
	pod.Status.InitContainerStatuses[0].State.Terminated.Reason = "Completed"
	mustNoErr(t, cl.Status().Update(ctx, pod))
	mustNoErr(t, cl.Get(ctx, forkKey, sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))

	mustReconcile(t, reconciler, forkKey, 0)
	mustNoErr(t, cl.Get(ctx, forkKey, fork))
	bs := fork.Status.Bootstrap
	if bs == nil || bs.Phase != databasev1alpha1.TerzoBootstrapPhaseReady || !bs.Verified || !bs.DataMaterialized ||
		bs.SourcePosture != sourcePostureCoexistingActive || bs.CutoverState != cutoverStateNotApplicable ||
		len(bs.Limitations) == 0 {
		t.Fatalf("unexpected verified branch-fork bootstrap status: %+v", bs)
	}

	// Deleting the original TerzoBackup after materialization must NEVER degrade the running fork.
	mustNoErr(t, cl.Delete(ctx, bkp))
	mustReconcile(t, reconciler, forkKey, 0)
	mustNoErr(t, cl.Get(ctx, forkKey, fork))
	if fork.Status.Phase != databasev1alpha1.TerzoPhaseReady || !fork.Status.Bootstrap.Verified {
		t.Fatalf("fork must stay Ready after source backup deletion, got phase=%s boot=%+v", fork.Status.Phase, fork.Status.Bootstrap)
	}
}

func assertFCMMigrationCutoverLifecycle(t *testing.T, ctx context.Context, reconciler *TerzoReconciler) {
	t.Helper()
	cl := reconciler.Client

	migKey := types.NamespacedName{Name: testFCMMigName, Namespace: unitNamespace}
	mig := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: migKey.Name, Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			TLSSecretName:   testFCMTLSSecret,
			UsersSecretName: testFCMUsersSec,
			BootstrapFrom: &databasev1alpha1.TerzoBootstrapFromSpec{
				Mode:                  databasev1alpha1.TerzoBootstrapModeMigration,
				Posture:               databasev1alpha1.TerzoBootstrapPostureCutover,
				TransferPath:          databasev1alpha1.TerzoBootstrapTransferObjectStorePITR,
				SourceInstanceName:    testFCMSourceName,
				SourceRetentionPolicy: databasev1alpha1.TerzoBootstrapSourceSuspendOnCutover,
				PointInTime: &databasev1alpha1.TerzoBootstrapPITRSpec{
					DatabaseName: "fcmdb",
					TargetLatest: true,
				},
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, mig))
	mustReconcile(t, reconciler, migKey, requeueProgressDelay)

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, migKey, sts))
	if len(sts.Spec.Template.Spec.InitContainers) != 1 {
		t.Fatalf("expected object-store-pitr initContainer on migration StatefulSet")
	}
	cmdArgs := strings.Join(sts.Spec.Template.Spec.InitContainers[0].Args, " ")
	if !strings.Contains(cmdArgs, "restore-pitr") || !strings.Contains(cmdArgs, "FCMDB") {
		t.Fatalf("expected restore-pitr FCMDB in initContainer args, got %s", cmdArgs)
	}

	// Mark migration StatefulSet Ready before cutoverApproved -> Ready + awaiting-approval.
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))

	mustReconcile(t, reconciler, migKey, 0)
	mustNoErr(t, cl.Get(ctx, migKey, mig))
	if mig.Status.Bootstrap.Phase != databasev1alpha1.TerzoBootstrapPhaseReady ||
		mig.Status.Bootstrap.CutoverState != cutoverStateAwaitingApproval {
		t.Fatalf("expected awaiting-approval before cutoverApproved=true, got %+v", mig.Status.Bootstrap)
	}

	// Approve cutover -> CutoverComplete + source suspended with PVC retained for rollback (FCM-7/FCM-8).
	mig.Spec.BootstrapFrom.CutoverApproved = true
	mig.Generation = 2
	mustNoErr(t, cl.Update(ctx, mig))
	mustReconcile(t, reconciler, migKey, 0)
	mustNoErr(t, cl.Get(ctx, migKey, mig))
	if mig.Status.Bootstrap.Phase != databasev1alpha1.TerzoBootstrapPhaseCutoverComplete ||
		mig.Status.Bootstrap.CutoverState != cutoverStateCompleted ||
		mig.Status.Bootstrap.SourcePosture != sourcePostureSuspendedOnCutover {
		t.Fatalf("expected CutoverComplete + suspended-on-cutover, got %+v", mig.Status.Bootstrap)
	}

	src := &databasev1alpha1.Terzo{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: testFCMSourceName}, src))
	if !src.Spec.Suspended {
		t.Fatalf("expected migration source %s to be suspended after approved cutover", testFCMSourceName)
	}
}
