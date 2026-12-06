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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

var _ = Describe("Terzo Controller", func() {
	const (
		testNamespace         = "default"
		testTerzoImage        = "registry.example/terzo:v1"
		testBackupTargetName  = "backup-target"
		testRestoreTargetName = "restore-target"
		testSourceBackupName  = "source-backup"
	)

	var (
		ctx        context.Context
		reconciler *TerzoReconciler
	)

	BeforeEach(func() {
		ctx = context.Background()
		reconciler = &TerzoReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(20),
		}
	})

	It("creates a durable, hardened workload and reports progress truthfully", func() {
		key := types.NamespacedName{Name: "basic", Namespace: testNamespace}
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image:   "registry.example/terzo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Storage: databasev1alpha1.TerzoStorageSpec{Size: resource.MustParse("20Gi")},
			},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())

		statefulSet := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(statefulSet.Spec.Replicas).NotTo(BeNil())
		Expect(*statefulSet.Spec.Replicas).To(Equal(int32(1)))
		Expect(statefulSet.Spec.ServiceName).To(Equal("basic-headless"))
		Expect(statefulSet.Spec.Template.Spec.AutomountServiceAccountToken).NotTo(BeNil())
		Expect(*statefulSet.Spec.Template.Spec.AutomountServiceAccountToken).To(BeFalse())
		container := statefulSet.Spec.Template.Spec.Containers[0]
		Expect(container.SecurityContext.ReadOnlyRootFilesystem).NotTo(BeNil())
		Expect(*container.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(container.SecurityContext.AllowPrivilegeEscalation).NotTo(BeNil())
		Expect(*container.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(container.SecurityContext.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
		Expect(container.Args).To(ContainElements("--flight", "127.0.0.1:50051"))
		Expect(container.Args).NotTo(ContainElement("--server"))
		Expect(statefulSet.Spec.VolumeClaimTemplates).To(HaveLen(1))
		Expect(statefulSet.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String()).To(Equal("20Gi"))
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy).NotTo(BeNil())
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))

		clientService := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, clientService)).To(Succeed())
		Expect(clientService.Spec.Ports).To(HaveLen(1))
		Expect(clientService.Spec.Ports[0].Name).To(Equal("flight"))
		headless := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "basic-headless", Namespace: testNamespace}, headless)).To(Succeed())
		Expect(headless.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))

		current := &databasev1alpha1.Terzo{}
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseProgressing))
		available := apimeta.FindStatusCondition(current.Status.Conditions, databasev1alpha1.ConditionAvailable)
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionFalse))
		Expect(current.Status.FlightEndpoint).To(Equal("grpc://basic.default.svc:50051"))

		statefulSet.Status.ObservedGeneration = statefulSet.Generation
		statefulSet.Status.Replicas = 1
		statefulSet.Status.ReadyReplicas = 1
		statefulSet.Status.CurrentReplicas = 1
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())
		result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseReady))
		available = apimeta.FindStatusCondition(current.Status.Conditions, databasev1alpha1.ConditionAvailable)
		Expect(available.Status).To(Equal(metav1.ConditionTrue))

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
	})

	It("bubbles a missing authentication Secret into degraded status without creating a workload", func() {
		key := types.NamespacedName{Name: "missing-auth", Namespace: testNamespace}
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: testTerzoImage, UsersSecretName: "terzo-users"},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())

		statefulSet := &appsv1.StatefulSet{}
		err = k8sClient.Get(ctx, key, statefulSet)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		current := &databasev1alpha1.Terzo{}
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseDegraded))
		degraded := apimeta.FindStatusCondition(current.Status.Conditions, databasev1alpha1.ConditionDegraded)
		Expect(degraded).NotTo(BeNil())
		Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(degraded.Message).To(ContainSubstring("secret terzo-users is missing"))

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
	})

	It("mounts validated authentication and TLS material and publishes a TLS endpoint", func() {
		key := types.NamespacedName{Name: "secure", Namespace: testNamespace}
		users := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secure-users", Namespace: key.Namespace}, Data: map[string][]byte{usersSecretKey: []byte("alice:hash")}}
		tls := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secure-tls", Namespace: key.Namespace}, Type: corev1.SecretTypeTLS, Data: map[string][]byte{corev1.TLSCertKey: []byte("certificate"), corev1.TLSPrivateKeyKey: []byte("private-key")}}
		Expect(k8sClient.Create(ctx, users)).To(Succeed())
		Expect(k8sClient.Create(ctx, tls)).To(Succeed())
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: testTerzoImage, UsersSecretName: users.Name, TLSSecretName: tls.Name},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		statefulSet := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		container := statefulSet.Spec.Template.Spec.Containers[0]
		Expect(container.Args).To(ContainElements(
			"--flight", "0.0.0.0:50051",
			"--users", "/etc/terzo/users/users.txt",
			"--tls-cert", "/etc/terzo/tls/tls.crt",
			"--tls-key", "/etc/terzo/tls/tls.key",
		))
		Expect(container.Args).NotTo(ContainElement("--server"))
		usersMount := findVolumeMount(container.VolumeMounts, usersVolumeName)
		Expect(usersMount).NotTo(BeNil())
		Expect(usersMount.ReadOnly).To(BeTrue())
		tlsMount := findVolumeMount(container.VolumeMounts, tlsVolumeName)
		Expect(tlsMount).NotTo(BeNil())
		Expect(tlsMount.ReadOnly).To(BeTrue())

		current := &databasev1alpha1.Terzo{}
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.FlightEndpoint).To(Equal("grpc+tls://secure.default.svc:50051"))
		initialSecretHash := statefulSet.Spec.Template.Annotations["database.terzo.io/secret-hash"]
		Expect(initialSecretHash).To(HaveLen(64))

		Expect(reconciler.requestsForSecret(ctx, users)).To(Equal([]reconcile.Request{{NamespacedName: key}}))
		Expect(reconciler.requestsForSecret(ctx, tls)).To(Equal([]reconcile.Request{{NamespacedName: key}}))
		Expect(reconciler.requestsForSecret(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "unrelated-secret", Namespace: key.Namespace},
		})).To(BeEmpty())
		Expect(reconciler.requestsForSecret(ctx, &corev1.Service{})).To(BeNil())

		By("keeping database.terzo.io/secret-hash deterministic across repeated reconciles")
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(statefulSet.Spec.Template.Annotations["database.terzo.io/secret-hash"]).To(Equal(initialSecretHash))

		By("updating database.terzo.io/secret-hash when a referenced TLS Secret is rotated")
		tls.Data[corev1.TLSCertKey] = []byte("rotated-certificate")
		Expect(k8sClient.Update(ctx, tls)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		rotatedSecretHash := statefulSet.Spec.Template.Annotations["database.terzo.io/secret-hash"]
		Expect(rotatedSecretHash).To(HaveLen(64))
		Expect(rotatedSecretHash).NotTo(Equal(initialSecretHash))

		By("updating database.terzo.io/secret-hash when users.txt in the referenced users Secret is rotated")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: users.Name, Namespace: key.Namespace}, users)).To(Succeed())
		users.Data["users.txt"] = []byte("alice:rotated-hash")
		Expect(k8sClient.Update(ctx, users)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		rotatedUsersSecretHash := statefulSet.Spec.Template.Annotations["database.terzo.io/secret-hash"]
		Expect(rotatedUsersSecretHash).To(HaveLen(64))
		Expect(rotatedUsersSecretHash).NotTo(Equal(rotatedSecretHash))
		Expect(rotatedUsersSecretHash).NotTo(Equal(initialSecretHash))

		By("updating database.terzo.io/secret-hash when an extra mounted key (ca.crt) is added and rotated")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tls.Name, Namespace: key.Namespace}, tls)).To(Succeed())
		tls.Data["ca.crt"] = []byte("ca-bundle-v1")
		Expect(k8sClient.Update(ctx, tls)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		caCertSecretHashV1 := statefulSet.Spec.Template.Annotations["database.terzo.io/secret-hash"]
		Expect(caCertSecretHashV1).To(HaveLen(64))
		Expect(caCertSecretHashV1).NotTo(Equal(rotatedUsersSecretHash))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tls.Name, Namespace: key.Namespace}, tls)).To(Succeed())
		tls.Data["ca.crt"] = []byte("ca-bundle-v2")
		Expect(k8sClient.Update(ctx, tls)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		caCertSecretHashV2 := statefulSet.Spec.Template.Annotations["database.terzo.io/secret-hash"]
		Expect(caCertSecretHashV2).To(HaveLen(64))
		Expect(caCertSecretHashV2).NotTo(Equal(caCertSecretHashV1))

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		Expect(k8sClient.Delete(ctx, users)).To(Succeed())
		Expect(k8sClient.Delete(ctx, tls)).To(Succeed())
	})

	It("reconciles in-place Terzo upgrades and rollbacks with revision-aware readiness", func() {
		const (
			revV1            = "upgradeable-rev1"
			revV2            = "upgradeable-rev2"
			testTerzoImageV2 = "registry.example/terzo:v2"
		)
		key := types.NamespacedName{Name: "upgradeable", Namespace: testNamespace}
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
			},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		statefulSet := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(statefulSet.Spec.Template.Annotations).NotTo(HaveKey("database.terzo.io/secret-hash"))

		statefulSet.Status.ObservedGeneration = statefulSet.Generation
		statefulSet.Status.Replicas = 1
		statefulSet.Status.ReadyReplicas = 1
		statefulSet.Status.CurrentReplicas = 1
		statefulSet.Status.CurrentRevision = revV1
		statefulSet.Status.UpdateRevision = revV1
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())
		Expect(isStatefulSetReady(statefulSet, testTerzoImage)).To(BeTrue())
		Expect(isStatefulSetReady(statefulSet, testTerzoImageV2)).To(BeFalse())
		Expect(isStatefulSetReady(&appsv1.StatefulSet{}, testTerzoImage)).To(BeFalse())

		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		current := &databasev1alpha1.Terzo{}
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseReady))
		Expect(current.Status.EffectiveImage).To(Equal(testTerzoImage))

		By("surfacing Progressing while an in-place upgrade rollout has CurrentRevision != UpdateRevision")
		current.Spec.Image = testTerzoImageV2
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(statefulSet.Spec.Template.Spec.Containers[0].Image).To(Equal(testTerzoImageV2))
		statefulSet.Status.ObservedGeneration = statefulSet.Generation
		statefulSet.Status.Replicas = 1
		statefulSet.Status.ReadyReplicas = 1
		statefulSet.Status.CurrentReplicas = 1
		statefulSet.Status.CurrentRevision = revV1
		statefulSet.Status.UpdateRevision = revV2
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())

		res, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())

		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseProgressing))
		Expect(current.Status.EffectiveImage).To(Equal(testTerzoImage))
		available := apimeta.FindStatusCondition(current.Status.Conditions, databasev1alpha1.ConditionAvailable)
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionFalse))

		By("transitioning to Ready once CurrentRevision converges to UpdateRevision")
		statefulSet.Status.CurrentRevision = revV2
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())

		res, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseReady))
		Expect(current.Status.EffectiveImage).To(Equal(testTerzoImageV2))

		By("surfacing Progressing during rollback and Ready once rolled back to the previous revision")
		current.Spec.Image = testTerzoImage
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(statefulSet.Spec.Template.Spec.Containers[0].Image).To(Equal(testTerzoImage))
		statefulSet.Status.ObservedGeneration = statefulSet.Generation
		statefulSet.Status.CurrentRevision = revV2
		statefulSet.Status.UpdateRevision = revV1
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())

		res, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseProgressing))
		Expect(current.Status.EffectiveImage).To(Equal(testTerzoImageV2))

		statefulSet.Status.CurrentRevision = revV1
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())

		res, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseReady))
		Expect(current.Status.EffectiveImage).To(Equal(testTerzoImage))

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
	})

	It("honors Delete PVC retention policy when configured on TerzoStorageSpec", func() {
		Expect(retentionPolicy(&databasev1alpha1.Terzo{})).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))

		key := types.NamespacedName{Name: "ephemeral-pvc", Namespace: testNamespace}
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				Storage: databasev1alpha1.TerzoStorageSpec{
					Size:            resource.MustParse("15Gi"),
					RetentionPolicy: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
				},
			},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		statefulSet := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy).NotTo(BeNil())
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).To(Equal(appsv1.DeletePersistentVolumeClaimRetentionPolicyType))
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))

		Expect(k8sClient.Delete(ctx, instance)).To(Succeed())
	})

	It("suspends and resumes a Terzo instance while retaining its PVC (UC-SSI)", func() {
		key := types.NamespacedName{Name: "suspendable", Namespace: testNamespace}
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image:     testTerzoImage,
				Suspended: true,
			},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(requeueWorkloadDelay))

		statefulSet := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(statefulSet.Spec.Replicas).NotTo(BeNil())
		Expect(*statefulSet.Spec.Replicas).To(Equal(int32(0)))
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))

		Expect(k8sClient.Get(ctx, key, instance)).To(Succeed())
		Expect(instance.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseProgressing))
		progressing := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionProgressing)
		Expect(progressing).NotTo(BeNil())
		Expect(progressing.Status).To(Equal(metav1.ConditionTrue))
		Expect(progressing.Reason).To(Equal("Suspending"))

		statefulSet.Status.ObservedGeneration = statefulSet.Generation
		statefulSet.Status.Replicas = 0
		statefulSet.Status.ReadyReplicas = 0
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())

		res, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		Expect(k8sClient.Get(ctx, key, instance)).To(Succeed())
		Expect(instance.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseSuspended))
		Expect(instance.Status.ReadyReplicas).To(Equal(int32(0)))
		available := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionAvailable)
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionFalse))
		Expect(available.Reason).To(Equal(reasonInstanceSuspended))
		progressing = apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionProgressing)
		Expect(progressing).NotTo(BeNil())
		Expect(progressing.Status).To(Equal(metav1.ConditionFalse))
		Expect(progressing.Reason).To(Equal("Suspended"))
		degraded := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionDegraded)
		Expect(degraded).NotTo(BeNil())
		Expect(degraded.Status).To(Equal(metav1.ConditionFalse))
		Expect(degraded.Reason).To(Equal(reasonAsExpected))

		instance.Spec.Suspended = false
		Expect(k8sClient.Update(ctx, instance)).To(Succeed())
		res, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(requeueWorkloadDelay))
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		Expect(*statefulSet.Spec.Replicas).To(Equal(int32(1)))

		statefulSet.Status.ObservedGeneration = statefulSet.Generation
		statefulSet.Status.Replicas = 1
		statefulSet.Status.ReadyReplicas = 1
		statefulSet.Status.CurrentReplicas = 1
		Expect(k8sClient.Status().Update(ctx, statefulSet)).To(Succeed())
		res, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(k8sClient.Get(ctx, key, instance)).To(Succeed())
		Expect(instance.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseReady))

		Expect(k8sClient.Delete(ctx, instance)).To(Succeed())
	})

	It("guards TerzoBackup deletion against active TerzoRestores and runs the archive cleanup Job (UC-DBK)", func() {
		backupReconciler := &TerzoBackupReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(20),
		}

		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: "dbk-target", Namespace: testNamespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: testTerzoImage},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		backupKey := types.NamespacedName{Name: "dbk-backup", Namespace: testNamespace}
		backup := &databasev1alpha1.TerzoBackup{
			ObjectMeta: metav1.ObjectMeta{Name: backupKey.Name, Namespace: backupKey.Namespace},
			Spec: databasev1alpha1.TerzoBackupSpec{
				InstanceName:     instance.Name,
				StorageClaimName: "dbk-archive-pvc",
				DeletionPolicy:   databasev1alpha1.TerzoBackupDeletionPolicyDelete,
			},
		}
		Expect(k8sClient.Create(ctx, backup)).To(Succeed())

		res, err := backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(requeueProgressDelay))

		bJobKey := types.NamespacedName{Name: backupJobName(backupKey.Name), Namespace: testNamespace}
		bJob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, bJobKey, bJob)).To(Succeed())
		bJob.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, bJob)).To(Succeed())

		res, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		restoreKey := types.NamespacedName{Name: "dbk-active-restore", Namespace: testNamespace}
		restore := &databasev1alpha1.TerzoRestore{
			ObjectMeta: metav1.ObjectMeta{Name: restoreKey.Name, Namespace: restoreKey.Namespace},
			Spec: databasev1alpha1.TerzoRestoreSpec{
				InstanceName: instance.Name,
				BackupName:   backupKey.Name,
			},
		}
		Expect(k8sClient.Create(ctx, restore)).To(Succeed())
		restore.Status.Phase = databasev1alpha1.TerzoRestorePhaseRunning
		Expect(k8sClient.Status().Update(ctx, restore)).To(Succeed())

		Expect(k8sClient.Get(ctx, backupKey, backup)).To(Succeed())
		Expect(k8sClient.Delete(ctx, backup)).To(Succeed())

		res, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(requeueProgressDelay))

		Expect(k8sClient.Get(ctx, backupKey, backup)).To(Succeed())
		degraded := apimeta.FindStatusCondition(backup.Status.Conditions, databasev1alpha1.ConditionDegraded)
		Expect(degraded).NotTo(BeNil())
		Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(degraded.Reason).To(Equal(reasonBackupInUseByRestore))

		cleanupJobKey := types.NamespacedName{Name: backupCleanupJobName(backupKey.Name), Namespace: testNamespace}
		cleanupJob := &batchv1.Job{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, cleanupJobKey, cleanupJob))).To(BeTrue())

		restore.Status.Phase = databasev1alpha1.TerzoRestorePhaseSucceeded
		Expect(k8sClient.Status().Update(ctx, restore)).To(Succeed())

		res, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(requeueProgressDelay))

		Expect(k8sClient.Get(ctx, cleanupJobKey, cleanupJob)).To(Succeed())
		cleanupContainer := cleanupJob.Spec.Template.Spec.Containers[0]
		Expect(cleanupContainer.Command).To(Equal([]string{"/bin/sh", "-ec", "rm -f /backup/dbk-backup.tar.gz"}))
		Expect(findVolumeMount(cleanupContainer.VolumeMounts, dataVolumeName)).To(BeNil())
		Expect(findPVCClaimName(cleanupJob.Spec.Template.Spec.Volumes, dataVolumeName)).To(BeEmpty())
		backupMount := findVolumeMount(cleanupContainer.VolumeMounts, backupVolumeName)
		Expect(backupMount).NotTo(BeNil())
		Expect(backupMount.ReadOnly).To(BeFalse())
		Expect(findPVCClaimName(cleanupJob.Spec.Template.Spec.Volumes, backupVolumeName)).To(Equal("dbk-archive-pvc"))

		cleanupJob.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, cleanupJob)).To(Succeed())

		res, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, backupKey, backup))).To(BeTrue())

		Expect(k8sClient.Delete(ctx, cleanupJob)).To(Succeed())
		Expect(k8sClient.Delete(ctx, bJob)).To(Succeed())
		Expect(k8sClient.Delete(ctx, restore)).To(Succeed())
		Expect(k8sClient.Delete(ctx, instance)).To(Succeed())
	})

	It("reconciles TerzoBackup prerequisites, restricted batch/v1 Job creation, and Succeeded/Failed transitions", func() {
		backupReconciler := &TerzoBackupReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(20),
		}

		missingRes, err := backupReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "nonexistent-backup", Namespace: testNamespace},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(missingRes.RequeueAfter).To(BeZero())

		backupKey := types.NamespacedName{Name: "daily-backup", Namespace: testNamespace}
		backup := &databasev1alpha1.TerzoBackup{
			ObjectMeta: metav1.ObjectMeta{Name: backupKey.Name, Namespace: backupKey.Namespace},
			Spec: databasev1alpha1.TerzoBackupSpec{
				InstanceName:     testBackupTargetName,
				StorageClaimName: "backup-archive-pvc",
			},
		}
		Expect(k8sClient.Create(ctx, backup)).To(Succeed())

		By("reporting PrerequisiteMissing when the target Terzo instance does not exist")
		res, err := backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())

		Expect(k8sClient.Get(ctx, backupKey, backup)).To(Succeed())
		Expect(backup.Status.Phase).To(Equal(databasev1alpha1.TerzoBackupPhaseFailed))
		degraded := apimeta.FindStatusCondition(backup.Status.Conditions, databasev1alpha1.ConditionDegraded)
		Expect(degraded).NotTo(BeNil())
		Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(degraded.Reason).To(Equal(reasonPrerequisiteMissing))
		Expect(degraded.Message).To(ContainSubstring("target Terzo instance backup-target is missing"))

		jobKey := types.NamespacedName{Name: backupJobName(backupKey.Name), Namespace: testNamespace}
		job := &batchv1.Job{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, jobKey, job))).To(BeTrue())

		By("creating an owned restricted batch/v1 Job once the Terzo instance exists")
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: testBackupTargetName, Namespace: testNamespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: testTerzoImage},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		res, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())

		Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
		Expect(job.OwnerReferences).To(HaveLen(1))
		Expect(job.OwnerReferences[0].Name).To(Equal(backup.Name))
		Expect(job.OwnerReferences[0].Kind).To(Equal("TerzoBackup"))

		podSpec := job.Spec.Template.Spec
		Expect(podSpec.SecurityContext).NotTo(BeNil())
		Expect(*podSpec.SecurityContext.RunAsNonRoot).To(BeTrue())
		Expect(*podSpec.SecurityContext.RunAsUser).To(Equal(int64(65532)))
		container := podSpec.Containers[0]
		Expect(*container.SecurityContext.RunAsNonRoot).To(BeTrue())
		Expect(*container.SecurityContext.RunAsUser).To(Equal(int64(65532)))
		Expect(*container.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(*container.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(container.SecurityContext.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
		dataMount := findVolumeMount(container.VolumeMounts, dataVolumeName)
		Expect(dataMount).NotTo(BeNil())
		Expect(dataMount.MountPath).To(Equal(dataMountPath))
		Expect(dataMount.ReadOnly).To(BeTrue())
		backupMount := findVolumeMount(container.VolumeMounts, backupVolumeName)
		Expect(backupMount).NotTo(BeNil())
		Expect(backupMount.MountPath).To(Equal(backupMountPath))
		Expect(findPVCClaimName(podSpec.Volumes, dataVolumeName)).To(Equal("data-backup-target-0"))
		Expect(findPVCClaimName(podSpec.Volumes, backupVolumeName)).To(Equal("backup-archive-pvc"))

		Expect(k8sClient.Get(ctx, backupKey, backup)).To(Succeed())
		Expect(backup.Status.Phase).To(Equal(databasev1alpha1.TerzoBackupPhaseRunning))

		By("transitioning TerzoBackup to Succeeded when the Job completes")
		job.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

		res, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		Expect(k8sClient.Get(ctx, backupKey, backup)).To(Succeed())
		Expect(backup.Status.Phase).To(Equal(databasev1alpha1.TerzoBackupPhaseSucceeded))
		Expect(backup.Status.ArtifactPath).To(Equal("/backup/daily-backup.tar.gz"))
		Expect(backup.Status.CompletedAt).NotTo(BeNil())
		available := apimeta.FindStatusCondition(backup.Status.Conditions, databasev1alpha1.ConditionAvailable)
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionTrue))

		By("reporting Failed when a backup Job fails")
		failedBackupKey := types.NamespacedName{Name: "failed-backup", Namespace: testNamespace}
		failedBackup := &databasev1alpha1.TerzoBackup{
			ObjectMeta: metav1.ObjectMeta{Name: failedBackupKey.Name, Namespace: failedBackupKey.Namespace},
			Spec: databasev1alpha1.TerzoBackupSpec{
				InstanceName:     testBackupTargetName,
				StorageClaimName: "backup-archive-pvc",
			},
		}
		Expect(k8sClient.Create(ctx, failedBackup)).To(Succeed())
		_, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: failedBackupKey})
		Expect(err).NotTo(HaveOccurred())
		failedJob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: backupJobName(failedBackupKey.Name), Namespace: testNamespace}, failedJob)).To(Succeed())
		failedJob.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, failedJob)).To(Succeed())
		_, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: failedBackupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, failedBackupKey, failedBackup)).To(Succeed())
		Expect(failedBackup.Status.Phase).To(Equal(databasev1alpha1.TerzoBackupPhaseFailed))

		Expect(k8sClient.Delete(ctx, failedJob)).To(Succeed())
		Expect(k8sClient.Delete(ctx, failedBackup)).To(Succeed())
		_, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: failedBackupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, job)).To(Succeed())
		Expect(k8sClient.Delete(ctx, backup)).To(Succeed())
		_, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, instance)).To(Succeed())
	})

	It("reconciles TerzoRestore prerequisites, owned restricted batch/v1 Job creation, and Succeeded/Failed transitions", func() {
		backupReconciler := &TerzoBackupReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(20),
		}
		restoreReconciler := &TerzoRestoreReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(20),
		}

		missingRes, err := restoreReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "nonexistent-restore", Namespace: testNamespace},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(missingRes.RequeueAfter).To(BeZero())

		restoreKey := types.NamespacedName{Name: "recover-instance", Namespace: testNamespace}
		restore := &databasev1alpha1.TerzoRestore{
			ObjectMeta: metav1.ObjectMeta{Name: restoreKey.Name, Namespace: restoreKey.Namespace},
			Spec: databasev1alpha1.TerzoRestoreSpec{
				InstanceName: testRestoreTargetName,
				BackupName:   testSourceBackupName,
			},
		}
		Expect(k8sClient.Create(ctx, restore)).To(Succeed())

		By("reporting PrerequisiteMissing when the target Terzo instance is missing")
		res, err := restoreReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: restoreKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())
		Expect(k8sClient.Get(ctx, restoreKey, restore)).To(Succeed())
		Expect(restore.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseFailed))

		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: testRestoreTargetName, Namespace: testNamespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: testTerzoImage},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		By("reporting PrerequisiteMissing when the referenced TerzoBackup is missing or not Succeeded")
		res, err = restoreReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: restoreKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())
		Expect(k8sClient.Get(ctx, restoreKey, restore)).To(Succeed())
		Expect(restore.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseFailed))

		backupKey := types.NamespacedName{Name: testSourceBackupName, Namespace: testNamespace}
		backup := &databasev1alpha1.TerzoBackup{
			ObjectMeta: metav1.ObjectMeta{Name: backupKey.Name, Namespace: backupKey.Namespace},
			Spec: databasev1alpha1.TerzoBackupSpec{
				InstanceName:     testRestoreTargetName,
				StorageClaimName: "restore-archive-pvc",
			},
		}
		Expect(k8sClient.Create(ctx, backup)).To(Succeed())
		_, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())

		// Backup is still Running, so Restore must remain blocked.
		res, err = restoreReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: restoreKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())
		Expect(k8sClient.Get(ctx, restoreKey, restore)).To(Succeed())
		Expect(restore.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseFailed))

		// Complete the backup Job so backup transitions to Succeeded.
		bJob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: backupJobName(backupKey.Name), Namespace: testNamespace}, bJob)).To(Succeed())
		bJob.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, bJob)).To(Succeed())
		_, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())

		By("creating an owned restricted batch/v1 restore Job once the source backup has Succeeded")
		res, err = restoreReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: restoreKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())

		rJobKey := types.NamespacedName{Name: restoreJobName(restoreKey.Name), Namespace: testNamespace}
		rJob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, rJobKey, rJob)).To(Succeed())
		Expect(rJob.OwnerReferences).To(HaveLen(1))
		Expect(rJob.OwnerReferences[0].Name).To(Equal(restore.Name))
		Expect(rJob.OwnerReferences[0].Kind).To(Equal("TerzoRestore"))

		podSpec := rJob.Spec.Template.Spec
		container := podSpec.Containers[0]
		Expect(*container.SecurityContext.RunAsNonRoot).To(BeTrue())
		Expect(*container.SecurityContext.RunAsUser).To(Equal(int64(65532)))
		Expect(*container.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(*container.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(container.SecurityContext.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
		dataMount := findVolumeMount(container.VolumeMounts, dataVolumeName)
		Expect(dataMount).NotTo(BeNil())
		Expect(dataMount.MountPath).To(Equal(dataMountPath))
		Expect(dataMount.ReadOnly).To(BeFalse())
		backupMount := findVolumeMount(container.VolumeMounts, backupVolumeName)
		Expect(backupMount).NotTo(BeNil())
		Expect(backupMount.MountPath).To(Equal(backupMountPath))
		Expect(backupMount.ReadOnly).To(BeTrue())
		Expect(findPVCClaimName(podSpec.Volumes, dataVolumeName)).To(Equal("data-restore-target-0"))
		Expect(findPVCClaimName(podSpec.Volumes, backupVolumeName)).To(Equal("restore-archive-pvc"))

		Expect(k8sClient.Get(ctx, restoreKey, restore)).To(Succeed())
		Expect(restore.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseRunning))

		By("transitioning TerzoRestore to Succeeded when the restore Job completes")
		rJob.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, rJob)).To(Succeed())

		res, err = restoreReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: restoreKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		Expect(k8sClient.Get(ctx, restoreKey, restore)).To(Succeed())
		Expect(restore.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseSucceeded))
		Expect(restore.Status.RestoredFrom).To(Equal("/backup/source-backup.tar.gz"))
		Expect(restore.Status.CompletedAt).NotTo(BeNil())
		available := apimeta.FindStatusCondition(restore.Status.Conditions, databasev1alpha1.ConditionAvailable)
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionTrue))

		By("reporting Failed when a restore Job fails")
		failedRestoreKey := types.NamespacedName{Name: "failed-restore", Namespace: testNamespace}
		failedRestore := &databasev1alpha1.TerzoRestore{
			ObjectMeta: metav1.ObjectMeta{Name: failedRestoreKey.Name, Namespace: failedRestoreKey.Namespace},
			Spec: databasev1alpha1.TerzoRestoreSpec{
				InstanceName: testRestoreTargetName,
				BackupName:   testSourceBackupName,
			},
		}
		Expect(k8sClient.Create(ctx, failedRestore)).To(Succeed())
		_, err = restoreReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: failedRestoreKey})
		Expect(err).NotTo(HaveOccurred())
		failedRJob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: restoreJobName(failedRestoreKey.Name), Namespace: testNamespace}, failedRJob)).To(Succeed())
		failedRJob.Status.Failed = 1
		Expect(k8sClient.Status().Update(ctx, failedRJob)).To(Succeed())
		_, err = restoreReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: failedRestoreKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, failedRestoreKey, failedRestore)).To(Succeed())
		Expect(failedRestore.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseFailed))

		Expect(k8sClient.Delete(ctx, failedRJob)).To(Succeed())
		Expect(k8sClient.Delete(ctx, failedRestore)).To(Succeed())
		Expect(k8sClient.Delete(ctx, rJob)).To(Succeed())
		Expect(k8sClient.Delete(ctx, restore)).To(Succeed())
		Expect(k8sClient.Delete(ctx, bJob)).To(Succeed())
		Expect(k8sClient.Delete(ctx, backup)).To(Succeed())
		_, err = backupReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: backupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, instance)).To(Succeed())
	})

	It("reconciles a 3-Pod HA cluster with PDB, PublishNotReadyAddresses, role-labeled Services, and Witness mode (UC-CHA)", func() {
		prober := newFakeHARoleProber()
		haReconciler := &TerzoReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(40),
			HAProber: prober,
		}

		const (
			envtestHAPod0 = "envtest-ha-0"
			envtestHAPod1 = "envtest-ha-1"
		)
		key := types.NamespacedName{Name: "envtest-ha", Namespace: testNamespace}
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				HighAvailability: &databasev1alpha1.TerzoHighAvailabilitySpec{
					Enabled:         true,
					Replicas:        2,
					Witness:         &databasev1alpha1.TerzoWitnessSpec{Enabled: true},
					SyncMode:        syncModeSync,
					MinSyncStandbys: 1,
					AntiAffinity:    "soft",
				},
				Workers: &databasev1alpha1.TerzoWorkersSpec{Replicas: 2},
			},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		res, err := haReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(requeueHAPollDelay))

		headless := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: headlessServiceName(instance), Namespace: testNamespace}, headless)).To(Succeed())
		Expect(headless.Spec.PublishNotReadyAddresses).To(BeTrue())

		clientSvc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, clientSvc)).To(Succeed())
		Expect(clientSvc.Spec.Selector).To(HaveKeyWithValue(roleLabelKey, rolePrimaryValue))

		roSvc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: readReplicaName(instance), Namespace: testNamespace}, roSvc)).To(Succeed())
		Expect(roSvc.Spec.Selector).To(HaveKeyWithValue(roleLabelKey, roleStandbyValue))

		pdb := &policyv1.PodDisruptionBudget{}
		Expect(k8sClient.Get(ctx, key, pdb)).To(Succeed())
		Expect(pdb.Spec.MinAvailable).NotTo(BeNil())
		Expect(pdb.Spec.MinAvailable.IntVal).To(Equal(int32(1)))

		dataSts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, dataSts)).To(Succeed())
		Expect(dataSts.Spec.PodManagementPolicy).To(Equal(appsv1.ParallelPodManagement))
		Expect(dataSts.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))

		witSts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: witnessStatefulSetName(instance), Namespace: testNamespace}, witSts)).To(Succeed())
		Expect(*witSts.Spec.Replicas).To(Equal(int32(1)))

		wkSvc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: workersHeadlessServiceName(instance), Namespace: testNamespace}, wkSvc)).To(Succeed())
		Expect(wkSvc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
		wkDep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: workersDeploymentName(instance), Namespace: testNamespace}, wkDep)).To(Succeed())
		Expect(*wkDep.Spec.Replicas).To(Equal(int32(2)))
		wkDep.Status.Replicas = 2
		wkDep.Status.ReadyReplicas = 2
		Expect(k8sClient.Status().Update(ctx, wkDep)).To(Succeed())

		// Create 2 Data Pods in envtest API server and verify real merge-patch role labeling + status persistence.
		pod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      envtestHAPod0,
				Namespace: testNamespace,
				Labels:    map[string]string{labelTerzoInstance: key.Name, componentLabelKey: componentData},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serviceBindingTypeValue, Image: testTerzoImage}}},
		}
		pod1 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      envtestHAPod1,
				Namespace: testNamespace,
				Labels:    map[string]string{labelTerzoInstance: key.Name, componentLabelKey: componentData},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: serviceBindingTypeValue, Image: testTerzoImage}}},
		}
		Expect(k8sClient.Create(ctx, pod0)).To(Succeed())
		Expect(k8sClient.Create(ctx, pod1)).To(Succeed())

		pod0.Status.Phase = corev1.PodRunning
		pod0.Status.PodIP = "10.20.0.1"
		pod0.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod0)).To(Succeed())

		pod1.Status.Phase = corev1.PodRunning
		pod1.Status.PodIP = "10.20.0.2"
		pod1.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod1)).To(Succeed())

		dataSts.Status.ObservedGeneration = dataSts.Generation
		dataSts.Status.Replicas = 2
		dataSts.Status.ReadyReplicas = 2
		dataSts.Status.UpdatedReplicas = 2
		Expect(k8sClient.Status().Update(ctx, dataSts)).To(Succeed())

		witSts.Status.ObservedGeneration = witSts.Generation
		witSts.Status.Replicas = 1
		witSts.Status.ReadyReplicas = 1
		witSts.Status.CurrentReplicas = 1
		Expect(k8sClient.Status().Update(ctx, witSts)).To(Succeed())

		prober.probes["10.20.0.1"] = &HARoleProbe{NodeID: 1, Role: rolePrimaryValue, Epoch: 7, Ready: true}
		prober.probes["10.20.0.2"] = &HARoleProbe{NodeID: 2, Role: roleStandbyValue, Epoch: 7, Ready: true}

		res, err = haReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(requeueHAPollDelay))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: envtestHAPod0, Namespace: testNamespace}, pod0)).To(Succeed())
		Expect(pod0.Labels).To(HaveKeyWithValue(roleLabelKey, rolePrimaryValue))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: envtestHAPod1, Namespace: testNamespace}, pod1)).To(Succeed())
		Expect(pod1.Labels).To(HaveKeyWithValue(roleLabelKey, roleStandbyValue))

		current := &databasev1alpha1.Terzo{}
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(databasev1alpha1.TerzoPhaseReady))
		Expect(current.Status.PrimaryPod).To(Equal(envtestHAPod0))
		Expect(current.Status.Epoch).To(Equal(int64(7)))
		Expect(current.Status.StandbyPods).To(Equal([]string{envtestHAPod1}))
		Expect(current.Status.ReadyWorkers).To(Equal(int32(2)))

		Expect(k8sClient.Delete(ctx, pod0)).To(Succeed())
		Expect(k8sClient.Delete(ctx, pod1)).To(Succeed())
		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
	})

	It("reconciles optional Terzo Studio Deployment and Service with TLS CA-only mount, suspend, and clean disablement", func() {
		key := types.NamespacedName{Name: "envtest-studio", Namespace: testNamespace}
		tlsSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-studio-tls", Namespace: testNamespace},
			Data: map[string][]byte{
				corev1.TLSCertKey:       []byte("-----BEGIN CERTIFICATE-----\nCERT\n-----END CERTIFICATE-----\n"),
				corev1.TLSPrivateKeyKey: []byte("-----BEGIN PRIVATE KEY-----\nKEY\n-----END PRIVATE KEY-----\n"),
			},
		}
		usersSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-studio-users", Namespace: testNamespace},
			Data:       map[string][]byte{usersSecretKey: []byte("admin:hash")},
		}
		llmSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-studio-llm", Namespace: testNamespace},
			Data:       map[string][]byte{"TERZO_LLM_API_KEY": []byte("test-key-v1")},
		}
		Expect(k8sClient.Create(ctx, tlsSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, usersSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, llmSecret)).To(Succeed())

		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image:           testTerzoImage,
				UsersSecretName: usersSecret.Name,
				TLSSecretName:   tlsSecret.Name,
				Studio: &databasev1alpha1.TerzoStudioSpec{
					Enabled: true,
					Image:   "ghcr.io/fischerjulian/terzo-studio:v1",
					LLM: &databasev1alpha1.TerzoStudioLLMSpec{
						Provider:              "gemini",
						CredentialsSecretName: llmSecret.Name,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		reconciler := &TerzoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		studioSvc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: studioServiceName(instance), Namespace: testNamespace}, studioSvc)).To(Succeed())
		Expect(studioSvc.Spec.Ports).To(HaveLen(1))
		Expect(studioSvc.Spec.Ports[0].Port).To(Equal(int32(8080)))

		studioDep := &appsv1.Deployment{}
		studioDepKey := types.NamespacedName{Name: studioDeploymentName(instance), Namespace: testNamespace}
		Expect(k8sClient.Get(ctx, studioDepKey, studioDep)).To(Succeed())
		Expect(*studioDep.Spec.Replicas).To(Equal(int32(1)))
		Expect(studioDep.Spec.Template.Spec.Containers[0].Args).To(ContainElements(
			"--flight", "grpc+tls://envtest-studio.default.svc:50051",
			"--read-only",
			"--tls-ca", "/etc/terzo/tls/tls.crt",
			"--llm-provider", "gemini",
		))
		// Verify ONLY tls.crt is projected and users.txt is never mounted.
		for _, v := range studioDep.Spec.Template.Spec.Volumes {
			if v.Secret != nil {
				Expect(v.Secret.SecretName).NotTo(Equal(usersSecret.Name))
				if v.Secret.SecretName == tlsSecret.Name {
					Expect(v.Secret.Items).To(ConsistOf(corev1.KeyToPath{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey}))
				}
			}
		}

		// Mark StatefulSet and Studio Deployment ready and check status.
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas = 1
		sts.Status.ReadyReplicas = 1
		sts.Status.CurrentReplicas = 1
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())

		studioDep.Status.ObservedGeneration = studioDep.Generation
		studioDep.Status.Replicas = 1
		studioDep.Status.ReadyReplicas = 1
		Expect(k8sClient.Status().Update(ctx, studioDep)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		current := &databasev1alpha1.Terzo{}
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.StudioReady).To(BeTrue())
		Expect(current.Status.StudioEndpoint).To(Equal("http://envtest-studio-studio.default.svc:8080"))

		// Disable spec.studio -> owned Deployment and Service are deleted cleanly.
		current.Spec.Studio.Enabled = false
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, studioDepKey, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: studioServiceName(instance), Namespace: testNamespace}, &corev1.Service{}))).To(BeTrue())

		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.StudioReady).To(BeFalse())
		Expect(current.Status.StudioEndpoint).To(BeEmpty())

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		Expect(k8sClient.Delete(ctx, tlsSecret)).To(Succeed())
		Expect(k8sClient.Delete(ctx, usersSecret)).To(Succeed())
		Expect(k8sClient.Delete(ctx, llmSecret)).To(Succeed())
	})

	It("enforces DR backup & Point-in-Time Recovery CEL validation and Job lifecycle (UC-PITR)", func() {
		const pitrInstanceName = "envtest-pitr-inst"
		// CEL rejects TerzoBackup without storageClaimName or objectStore.
		badBkp := &databasev1alpha1.TerzoBackup{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-bkp-neither", Namespace: testNamespace},
			Spec:       databasev1alpha1.TerzoBackupSpec{InstanceName: pitrInstanceName},
		}
		Expect(k8sClient.Create(ctx, badBkp)).NotTo(Succeed())

		// CEL rejects TerzoRestore without backupName or pointInTime.
		badRst := &databasev1alpha1.TerzoRestore{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-rst-neither", Namespace: testNamespace},
			Spec:       databasev1alpha1.TerzoRestoreSpec{InstanceName: pitrInstanceName},
		}
		Expect(k8sClient.Create(ctx, badRst)).NotTo(Succeed())

		s3Secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-pitr-s3", Namespace: testNamespace},
			Data:       map[string][]byte{unitAWSAccessKeyID: []byte("ak"), unitAWSSecretAccessKey: []byte("sk")},
		}
		Expect(k8sClient.Create(ctx, s3Secret)).To(Succeed())

		instKey := types.NamespacedName{Name: pitrInstanceName, Namespace: testNamespace}
		inst := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: instKey.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				Backup: &databasev1alpha1.TerzoBackupArchiveSpec{
					ArchiveStore: &databasev1alpha1.TerzoObjectStoreSpec{
						URL:                   "s3://terzo-dr/envtest",
						CredentialsSecretName: s3Secret.Name,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())

		// Off-cluster DR backup succeeds through TerzoBackupReconciler without a backup PVC.
		bkpReconciler := &TerzoBackupReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		drBkpKey := types.NamespacedName{Name: "envtest-dr-bkp", Namespace: testNamespace}
		drBkp := &databasev1alpha1.TerzoBackup{
			ObjectMeta: metav1.ObjectMeta{Name: drBkpKey.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoBackupSpec{
				InstanceName: instKey.Name,
				DatabaseName: "ENVGEO",
				ObjectStore: &databasev1alpha1.TerzoObjectStoreSpec{
					URL:                   "s3://terzo-dr/envtest",
					CredentialsSecretName: s3Secret.Name,
				},
			},
		}
		Expect(k8sClient.Create(ctx, drBkp)).To(Succeed())
		_, err := bkpReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: drBkpKey})
		Expect(err).NotTo(HaveOccurred())
		bkpJob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: backupJobName(drBkp.Name), Namespace: testNamespace}, bkpJob)).To(Succeed())
		Expect(bkpJob.Spec.Template.Spec.Containers[0].Args[0]).To(ContainSubstring("dr-backup"))
		Expect(bkpJob.Spec.Template.Spec.Containers[0].Args[0]).To(ContainSubstring("/tmp/dr-snap"))
		Expect(bkpJob.Spec.Template.Spec.Containers[0].Args).To(ContainElement("s3://terzo-dr/envtest"))

		// PITR restore enforces InstanceNotSuspended first, then spawns restricted `restore-pitr` Job when suspended.
		rstReconciler := &TerzoRestoreReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		pitrKey := types.NamespacedName{Name: "envtest-pitr-rst", Namespace: testNamespace}
		pitrRst := &databasev1alpha1.TerzoRestore{
			ObjectMeta: metav1.ObjectMeta{Name: pitrKey.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoRestoreSpec{
				InstanceName: instKey.Name,
				PointInTime: &databasev1alpha1.TerzoPointInTimeSpec{
					DatabaseName: "ENVGEO",
					TargetTime:   "2026-12-02T10:15:30Z",
				},
			},
		}
		Expect(k8sClient.Create(ctx, pitrRst)).To(Succeed())

		// CEL immutability: mutating spec.pointInTime after creation must be rejected.
		mutated := pitrRst.DeepCopy()
		mutated.Spec.PointInTime.TargetTime = "2026-12-02T11:00:00Z"
		Expect(k8sClient.Update(ctx, mutated)).NotTo(Succeed())

		_, err = rstReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: pitrKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, pitrKey, pitrRst)).To(Succeed())
		Expect(pitrRst.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseFailed))

		// Suspend target instance -> PITR Job is created and converges cleanly.
		Expect(k8sClient.Get(ctx, instKey, inst)).To(Succeed())
		inst.Spec.Suspended = true
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())

		_, err = rstReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: pitrKey})
		Expect(err).NotTo(HaveOccurred())
		pitrJob := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: restoreJobName(pitrRst.Name), Namespace: testNamespace}, pitrJob)).To(Succeed())
		Expect(pitrJob.Spec.Template.Spec.Containers[0].Args).To(ContainElements("restore-pitr", "--target-time", "2026-12-02T10:15:30Z"))

		pitrJob.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, pitrJob)).To(Succeed())
		_, err = rstReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: pitrKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, pitrKey, pitrRst)).To(Succeed())
		Expect(pitrRst.Status.Phase).To(Equal(databasev1alpha1.TerzoRestorePhaseSucceeded))
		Expect(pitrRst.Status.RecoveryPoint).To(Equal("time=2026-12-02T10:15:30Z"))
		Expect(pitrRst.Status.TargetDatabase).To(Equal("ENVGEO"))

		Expect(k8sClient.Delete(ctx, pitrRst)).To(Succeed())
		Expect(k8sClient.Delete(ctx, drBkp)).To(Succeed())
		_, _ = bkpReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: drBkpKey})
		Expect(k8sClient.Delete(ctx, inst)).To(Succeed())
		Expect(k8sClient.Delete(ctx, s3Secret)).To(Succeed())
	})

	It("enforces TerzoBinding CEL validation, least-privilege & finalizer-guarded revocation (UC-CSB / UC-DSB)", func() {
		tlsSec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "env-bind-tls", Namespace: testNamespace},
			Data: map[string][]byte{
				corev1.TLSCertKey:       []byte("-----BEGIN CERTIFICATE-----\nENV\n-----END CERTIFICATE-----\n"),
				corev1.TLSPrivateKeyKey: []byte("-----BEGIN PRIVATE KEY-----\nENV\n-----END PRIVATE KEY-----\n"),
			},
		}
		Expect(k8sClient.Create(ctx, tlsSec)).To(Succeed())

		inst := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: "env-bind-db", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image:         testTerzoImage,
				TLSSecretName: tlsSec.Name,
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())
		inst.Status.Phase = databasev1alpha1.TerzoPhaseReady
		Expect(k8sClient.Status().Update(ctx, inst)).To(Succeed())

		// CEL validation rejects credential-reference without credentialsSecretRef.
		badRef := &databasev1alpha1.TerzoBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "env-bad-ref", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoBindingSpec{
				InstanceName: inst.Name,
				Type:         databasev1alpha1.TerzoBindingTypeCredentialReference,
			},
		}
		Expect(k8sClient.Create(ctx, badRef)).NotTo(Succeed())

		// CEL validation rejects role=custom without customRights.
		badCustom := &databasev1alpha1.TerzoBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "env-bad-custom", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoBindingSpec{
				InstanceName: inst.Name,
				Role:         databasev1alpha1.TerzoBindingRoleCustom,
			},
		}
		Expect(k8sClient.Create(ctx, badCustom)).NotTo(Succeed())

		// Valid credential binding passes admission, enforces immutability, grants, publishes & revokes cleanly.
		bKey := types.NamespacedName{Name: "env-app-bind", Namespace: testNamespace}
		binding := &databasev1alpha1.TerzoBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bKey.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoBindingSpec{
				InstanceName: inst.Name,
				Role:         databasev1alpha1.TerzoBindingRoleReadWrite,
				Database:     "envdb",
			},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())

		// Immutability CEL rejects changing spec.instanceName or spec.type.
		mutated := binding.DeepCopy()
		mutated.Spec.InstanceName = "other-db"
		Expect(k8sClient.Update(ctx, mutated)).NotTo(Succeed())

		bindRec := &TerzoBindingReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Verifier: newFakeBindingVerifier(),
		}
		_, err := bindRec.Reconcile(ctx, reconcile.Request{NamespacedName: bKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, bKey, binding)).To(Succeed())
		Expect(binding.Status.Phase).To(Equal(databasev1alpha1.TerzoBindingPhaseReady))
		Expect(binding.Status.BackendGranted).To(BeTrue())
		Expect(binding.Status.Published).To(BeTrue())
		Expect(binding.Status.Binding).NotTo(BeNil())
		Expect(binding.Status.Binding.Name).To(Equal("env-app-bind-binding"))

		pubSec := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "env-app-bind-binding", Namespace: testNamespace}, pubSec)).To(Succeed())
		Expect(string(pubSec.Data[bindingSecretTypeKey])).To(Equal(serviceBindingTypeValue))
		Expect(string(pubSec.Data[bindingSecretRightsKey])).To(Equal("write=ENVDB"))

		// Delete binding -> revokes from managed-users, deletes consumer Secret, removes finalizer.
		Expect(k8sClient.Delete(ctx, binding)).To(Succeed())
		_, err = bindRec.Reconcile(ctx, reconcile.Request{NamespacedName: bKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, bKey, &databasev1alpha1.TerzoBinding{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "env-app-bind-binding", Namespace: testNamespace}, &corev1.Secret{}))).To(BeTrue())

		Expect(k8sClient.Delete(ctx, inst)).To(Succeed())
		Expect(k8sClient.Delete(ctx, tlsSec)).To(Succeed())
	})

	It("enforces TerzoBackupSchedule CEL validation, recurring instantiation, DBK-2 restore-safe pruning, and pause/resume (UC-SBK)", func() {
		inst := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: "env-sched-db", Namespace: testNamespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: testTerzoImage},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())

		// CEL rejects backupTemplate without storageClaimName or objectStore.
		badTarget := &databasev1alpha1.TerzoBackupSchedule{
			ObjectMeta: metav1.ObjectMeta{Name: "env-sched-bad-target", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoBackupScheduleSpec{
				InstanceName: inst.Name,
				Schedule:     testCronEvery5Min,
			},
		}
		Expect(k8sClient.Create(ctx, badTarget)).NotTo(Succeed())

		// CEL rejects objectStore backupTemplate without databaseName.
		badDR := &databasev1alpha1.TerzoBackupSchedule{
			ObjectMeta: metav1.ObjectMeta{Name: "env-sched-bad-dr", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoBackupScheduleSpec{
				InstanceName: inst.Name,
				Schedule:     testCronEvery5Min,
				BackupTemplate: databasev1alpha1.TerzoBackupTemplateSpec{
					ObjectStore: &databasev1alpha1.TerzoObjectStoreSpec{URL: "s3://terzo-dr/sched"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, badDR)).NotTo(Succeed())

		// Valid schedule passes admission, enforces instanceName immutability, creates recurring backups & respects DBK-2 on prune.
		schedKey := types.NamespacedName{Name: "env-sched-valid", Namespace: testNamespace}
		keepOne := int32(1)
		freshSecs := int64(1800)
		sched := &databasev1alpha1.TerzoBackupSchedule{
			ObjectMeta: metav1.ObjectMeta{Name: schedKey.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoBackupScheduleSpec{
				InstanceName:              inst.Name,
				Schedule:                  testCronEvery5Min,
				TimeZone:                  defaultTimeZone,
				FreshnessThresholdSeconds: &freshSecs,
				BackupTemplate: databasev1alpha1.TerzoBackupTemplateSpec{
					StorageClaimName: "env-sched-pvc",
					DatabaseName:     "ENVSCHED",
					DeletionPolicy:   databasev1alpha1.TerzoBackupDeletionPolicyRetain,
				},
				Retention: databasev1alpha1.TerzoBackupRetentionSpec{
					SuccessfulBackupsHistoryLimit: &keepOne,
				},
			},
		}
		Expect(k8sClient.Create(ctx, sched)).To(Succeed())

		mutated := sched.DeepCopy()
		mutated.Spec.InstanceName = "other-db"
		Expect(k8sClient.Update(ctx, mutated)).NotTo(Succeed())

		// Use a deterministic clock anchored after the server-assigned CreationTimestamp.
		Expect(k8sClient.Get(ctx, schedKey, sched)).To(Succeed())
		base := sched.CreationTimestamp.Time.UTC().Truncate(time.Minute)
		now := base.Add(6 * time.Minute)
		schedRec := &TerzoBackupScheduleReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(20),
			Now:      func() time.Time { return now },
		}
		bkpRec := &TerzoBackupReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

		_, err := schedRec.Reconcile(ctx, reconcile.Request{NamespacedName: schedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, schedKey, sched)).To(Succeed())
		Expect(sched.Status.TotalScheduled).To(Equal(int64(1)))
		run1Name := sched.Status.LastBackupName
		Expect(run1Name).NotTo(BeEmpty())

		// Reconcile run1 through TerzoBackupReconciler so it gets the backup-cleanup finalizer and succeeds.
		run1Key := types.NamespacedName{Name: run1Name, Namespace: testNamespace}
		_, err = bkpRec.Reconcile(ctx, reconcile.Request{NamespacedName: run1Key})
		Expect(err).NotTo(HaveOccurred())
		job1 := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: backupJobName(run1Name), Namespace: testNamespace}, job1)).To(Succeed())
		job1.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job1)).To(Succeed())
		_, err = bkpRec.Reconcile(ctx, reconcile.Request{NamespacedName: run1Key})
		Expect(err).NotTo(HaveOccurred())

		// Create an active TerzoRestore referencing run1 (DBK-2 guard test during retention pruning!).
		activeRst := &databasev1alpha1.TerzoRestore{
			ObjectMeta: metav1.ObjectMeta{Name: "env-sched-rst", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoRestoreSpec{
				InstanceName: inst.Name,
				BackupName:   run1Name,
			},
		}
		Expect(k8sClient.Create(ctx, activeRst)).To(Succeed())

		// Advance 5 minutes to trigger run2, mark run2 Succeeded, and reconcile schedule -> retention issues Delete on run1!
		now = now.Add(5 * time.Minute)
		_, err = schedRec.Reconcile(ctx, reconcile.Request{NamespacedName: schedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, schedKey, sched)).To(Succeed())
		run2Name := sched.Status.LastBackupName
		Expect(run2Name).NotTo(Equal(run1Name))

		run2Key := types.NamespacedName{Name: run2Name, Namespace: testNamespace}
		_, err = bkpRec.Reconcile(ctx, reconcile.Request{NamespacedName: run2Key})
		Expect(err).NotTo(HaveOccurred())
		job2 := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: backupJobName(run2Name), Namespace: testNamespace}, job2)).To(Succeed())
		job2.Status.Succeeded = 1
		Expect(k8sClient.Status().Update(ctx, job2)).To(Succeed())
		_, err = bkpRec.Reconcile(ctx, reconcile.Request{NamespacedName: run2Key})
		Expect(err).NotTo(HaveOccurred())

		_, err = schedRec.Reconcile(ctx, reconcile.Request{NamespacedName: schedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, schedKey, sched)).To(Succeed())
		Expect(sched.Status.PrunedCount).To(Equal(int64(1)))
		Expect(sched.Status.LastPrunedBackup).To(Equal(run1Name))
		Expect(sched.Status.LastSuccessfulBackupName).To(Equal(run2Name))
		Expect(sched.Status.Phase).To(Equal(databasev1alpha1.TerzoBackupSchedulePhaseActive))

		// Because activeRst is non-terminal, TerzoBackupReconciler keeps run1 alive via DBK-2 finalizer!
		_, err = bkpRec.Reconcile(ctx, reconcile.Request{NamespacedName: run1Key})
		Expect(err).NotTo(HaveOccurred())
		run1Obj := &databasev1alpha1.TerzoBackup{}
		Expect(k8sClient.Get(ctx, run1Key, run1Obj)).To(Succeed())
		Expect(run1Obj.DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(apimeta.FindStatusCondition(run1Obj.Status.Conditions, databasev1alpha1.ConditionDegraded).Reason).To(Equal(reasonBackupInUseByRestore))

		// Finish activeRst -> run1 finalizer releases cleanly!
		Expect(k8sClient.Delete(ctx, activeRst)).To(Succeed())
		_, err = bkpRec.Reconcile(ctx, reconcile.Request{NamespacedName: run1Key})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, run1Key, &databasev1alpha1.TerzoBackup{}))).To(BeTrue())

		// Pause schedule -> Phase=Paused, NextScheduleTime=nil.
		Expect(k8sClient.Get(ctx, schedKey, sched)).To(Succeed())
		sched.Spec.Suspended = true
		Expect(k8sClient.Update(ctx, sched)).To(Succeed())
		_, err = schedRec.Reconcile(ctx, reconcile.Request{NamespacedName: schedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, schedKey, sched)).To(Succeed())
		Expect(sched.Status.Phase).To(Equal(databasev1alpha1.TerzoBackupSchedulePhasePaused))
		Expect(sched.Status.NextScheduleTime).To(BeNil())

		// Cleanup envtest objects.
		Expect(k8sClient.Delete(ctx, sched)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &databasev1alpha1.TerzoBackup{ObjectMeta: metav1.ObjectMeta{Name: run2Name, Namespace: testNamespace}})).To(Succeed())
		_, _ = bkpRec.Reconcile(ctx, reconcile.Request{NamespacedName: run2Key})
		Expect(k8sClient.Delete(ctx, inst)).To(Succeed())
	})

	It("enforces MaintenanceWindow CEL validation, rollout deferral, audited security-override, and window-open dispatch (UC-MWM)", func() {
		// CEL rejects enabled=true without schedule or explicit timeZone (MWM-10).
		badNoSched := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: "env-mwm-nosched", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				MaintenanceWindow: &databasev1alpha1.TerzoMaintenanceWindowSpec{
					Enabled:  true,
					TimeZone: defaultTimeZone,
				},
			},
		}
		Expect(k8sClient.Create(ctx, badNoSched)).NotTo(Succeed())

		badNoTZ := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: "env-mwm-notz", Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				MaintenanceWindow: &databasev1alpha1.TerzoMaintenanceWindowSpec{
					Enabled:  true,
					Schedule: testMaintScheduleSun3AM,
				},
			},
		}
		Expect(k8sClient.Create(ctx, badNoTZ)).NotTo(Succeed())

		// Valid Terzo with closed maintenance window (Thursday 10:00 UTC, window Sunday 03:00 Europe/Berlin).
		now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
		rec := &TerzoReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events.NewFakeRecorder(30),
			Now:      func() time.Time { return now },
		}
		key := types.NamespacedName{Name: "env-mwm-db", Namespace: testNamespace}
		inst := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				MaintenanceWindow: &databasev1alpha1.TerzoMaintenanceWindowSpec{
					Enabled:         true,
					Schedule:        testMaintScheduleSun3AM,
					DurationMinutes: 60,
					TimeZone:        testMaintBerlinTZ,
				},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas = 1
		sts.Status.ReadyReplicas = 1
		sts.Status.CurrentReplicas = 1
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		// Patch image while window is closed -> deferred cleanly.
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		inst.Spec.Image = "ghcr.io/example/terzo:v2"
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(testTerzoImage))
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		Expect(inst.Status.MaintenanceWindow).NotTo(BeNil())
		Expect(inst.Status.MaintenanceWindow.WindowOpen).To(BeFalse())
		Expect(inst.Status.MaintenanceWindow.PendingOperations).To(HaveLen(1))
		Expect(inst.Status.MaintenanceWindow.PendingOperations[0].Class).To(Equal(opClassImageUpgrade))

		// Explicit security-override dispatches immediately and persists audit trail in status.
		inst.Spec.MaintenanceWindow.Override = &databasev1alpha1.TerzoMaintenanceOverrideSpec{
			Class:      databasev1alpha1.TerzoMaintenanceOverrideSecurity,
			Reason:     "CVE-2026-42424 KEV",
			Actor:      "envtest-secops",
			Generation: inst.Generation + 1,
		}
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("ghcr.io/example/terzo:v2"))
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		Expect(inst.Status.MaintenanceWindow.PendingOperations).To(BeEmpty())
		Expect(inst.Status.MaintenanceWindow.OverrideAuditTrail).To(HaveLen(1))
		Expect(inst.Status.MaintenanceWindow.OverrideAuditTrail[0].Reason).To(Equal("CVE-2026-42424 KEV"))

		// Defer another image update, then advance virtual clock into Sunday 02:15 UTC (03:15 Berlin) -> auto-dispatches!
		inst.Spec.Image = "ghcr.io/example/terzo:v3"
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("ghcr.io/example/terzo:v2"))

		now = time.Date(2026, 12, 6, 2, 15, 0, 0, time.UTC)
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("ghcr.io/example/terzo:v3"))
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		Expect(inst.Status.MaintenanceWindow.WindowOpen).To(BeTrue())
		Expect(inst.Status.MaintenanceWindow.PendingOperations).To(BeEmpty())

		Expect(k8sClient.Delete(ctx, inst)).To(Succeed())
	})

	It("passes spec.streaming flags through to standalone and HA StatefulSets (Plan 0005 / Phase 8.6)", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "envtest-streaming", Namespace: testNamespace}
		tier0MB := int32(768)

		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				Streaming: &databasev1alpha1.TerzoStreamingSpec{
					Tier0MaxMB:      &tier0MB,
					CompactInterval: "3s",
				},
			},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		reconciler := &TerzoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Args).To(ContainElements(
			"--stream-tier0-max-mb", "768",
			"--stream-compact-interval", "3s",
		))

		Expect(k8sClient.Delete(ctx, instance)).To(Succeed())
	})

	It("enforces DS-24 lifecycle policy defaults (mutable retentionPolicy, immutable size, deletionProtection, retained PVC guard)", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "envtest-ds24", Namespace: testNamespace}

		// Pre-create retained PVC to prove DS-24 Entry 3 refusal before explicit adoption.
		retained := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "data-envtest-ds24-0", Namespace: testNamespace},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
		Expect(k8sClient.Create(ctx, retained)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, retained) }()

		delProt := true
		inst := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image:              testTerzoImage,
				DeletionProtection: &delProt,
				Storage: databasev1alpha1.TerzoStorageSpec{
					Size:            resource.MustParse("1Gi"),
					RetentionPolicy: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
				},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())

		rec := &TerzoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		Expect(apimeta.FindStatusCondition(inst.Status.Conditions, databasev1alpha1.ConditionDegraded).Reason).To(Equal(reasonRetainedPVCExists))

		// CEL allows mutating retentionPolicy & adoptExistingPVC, but rejects mutating size (DS-24 Entry 2).
		inst.Spec.Storage.Size = resource.MustParse("2Gi")
		Expect(k8sClient.Update(ctx, inst)).NotTo(Succeed())

		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		inst.Spec.Storage.AdoptExistingPVC = true
		inst.Spec.Storage.RetentionPolicy = appsv1.DeletePersistentVolumeClaimRetentionPolicyType
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).To(Equal(appsv1.DeletePersistentVolumeClaimRetentionPolicyType))

		// DS-24 Entry 1: deletionProtection blocks delete until disabled.
		Expect(k8sClient.Delete(ctx, inst)).To(Succeed())
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		Expect(inst.DeletionTimestamp.IsZero()).To(BeFalse())

		delOff := false
		inst.Spec.DeletionProtection = &delOff
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())
		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, inst))).To(BeTrue())
	})

	It("reconciles declarative Disaster Recovery posture and rehearsal Job (UC-DR)", func() {
		ctx := context.Background()
		const envtestDRS3Secret = "envtest-dr-s3"
		key := types.NamespacedName{Name: "envtest-dr", Namespace: testNamespace}
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: envtestDRS3Secret, Namespace: testNamespace},
			Data:       map[string][]byte{"AWS_ACCESS_KEY_ID": []byte("a"), "AWS_SECRET_ACCESS_KEY": []byte("b")},
		}
		Expect(k8sClient.Create(ctx, sec)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, sec) }()

		targetRPO := int64(300)
		targetRTO := int64(600)
		inst := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				Backup: &databasev1alpha1.TerzoBackupArchiveSpec{
					ArchiveStore: &databasev1alpha1.TerzoObjectStoreSpec{
						URL:                   "s3://dr-bucket/envtest",
						Endpoint:              "http://minio.default.svc:9000",
						CredentialsSecretName: envtestDRS3Secret,
						AllowHTTP:             true,
					},
				},
				DisasterRecovery: &databasev1alpha1.TerzoDisasterRecoverySpec{
					Enabled:              true,
					Posture:              databasev1alpha1.TerzoDRPosturePilotLight,
					DisasterScope:        databasev1alpha1.TerzoDRScopeSiteLoss,
					SiteName:             "site-a",
					SecondarySiteName:    "site-b",
					TargetRPOSeconds:     &targetRPO,
					TargetRTOSeconds:     &targetRTO,
					DrillCadence:         databasev1alpha1.TerzoDRDrillCadenceQuarterly,
					EmergencySecretNames: []string{envtestDRS3Secret},
					Failover: &databasev1alpha1.TerzoDRFailoverSpec{
						Mode:           databasev1alpha1.TerzoDRFailoverModeRehearsal,
						SourceSite:     "site-a",
						TargetDatabase: "drdb",
						TargetLatest:   true,
						InitiatedBy:    "envtest",
						Reason:         "smoke-rehearsal",
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())

		rec := &TerzoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		Expect(inst.Status.DisasterRecovery).NotTo(BeNil())
		Expect(inst.Status.DisasterRecovery.EmergencyInputsVerified).To(BeTrue())
		Expect(inst.Status.DisasterRecovery.FailoverPhase).To(Equal(databasev1alpha1.TerzoDRFailoverPhaseExecuting))

		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: inst.Status.DisasterRecovery.FailoverJobName}, job)).To(Succeed())
		job.Status.Succeeded = 1
		now := metav1.Now()
		job.Status.StartTime = &now
		job.Status.CompletionTime = &now
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

		_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		Expect(inst.Status.DisasterRecovery.FailoverPhase).To(Equal(databasev1alpha1.TerzoDRFailoverPhaseVerified))
		Expect(inst.Status.DisasterRecovery.DrillStatus).To(Equal(drDrillCurrent))
		Expect(apimeta.FindStatusCondition(inst.Status.Conditions, databasev1alpha1.ConditionDisasterRecoveryReady).Status).To(Equal(metav1.ConditionTrue))

		Expect(k8sClient.Delete(ctx, inst)).To(Succeed())
	})

	It("enforces CEL immutability on bootstrapFrom identity while permitting cutoverApproved (UC-FCM)", func() {
		ctx := context.Background()
		const envtestFCMKeyName = "envtest-fcm-mig"
		const envtestFCMS3Sec = "envtest-fcm-s3"

		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: envtestFCMS3Sec, Namespace: testNamespace},
			Data:       map[string][]byte{"AWS_ACCESS_KEY_ID": []byte("a"), "AWS_SECRET_ACCESS_KEY": []byte("b")},
		}
		Expect(k8sClient.Create(ctx, sec)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, sec) }()

		key := types.NamespacedName{Name: envtestFCMKeyName, Namespace: testNamespace}
		inst := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: testNamespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: testTerzoImage,
				BootstrapFrom: &databasev1alpha1.TerzoBootstrapFromSpec{
					Mode:         databasev1alpha1.TerzoBootstrapModeMigration,
					Posture:      databasev1alpha1.TerzoBootstrapPostureCutover,
					TransferPath: databasev1alpha1.TerzoBootstrapTransferObjectStorePITR,
					ArchiveStore: &databasev1alpha1.TerzoObjectStoreSpec{
						URL:                   "s3://fcm-envtest/archive",
						Endpoint:              "http://minio.default.svc:9000",
						CredentialsSecretName: envtestFCMS3Sec,
						AllowHTTP:             true,
					},
					PointInTime: &databasev1alpha1.TerzoBootstrapPITRSpec{
						DatabaseName: "FCMDB",
						TargetLatest: true,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, inst) }()

		// Real kube-apiserver CEL rejects mutating bootstrapFrom.mode.
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		inst.Spec.BootstrapFrom.Mode = databasev1alpha1.TerzoBootstrapModeBranchFork
		Expect(k8sClient.Update(ctx, inst)).To(HaveOccurred())

		// Real kube-apiserver CEL allows mutating cutoverApproved=true.
		Expect(k8sClient.Get(ctx, key, inst)).To(Succeed())
		inst.Spec.BootstrapFrom.CutoverApproved = true
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())

		rec := &TerzoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		Expect(sts.Spec.Template.Spec.InitContainers[0].Name).To(Equal(bootstrapInitContainerName))
	})
})

func findVolumeMount(mounts []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].Name == name {
			return &mounts[i]
		}
	}
	return nil
}

func findPVCClaimName(volumes []corev1.Volume, name string) string {
	for i := range volumes {
		if volumes[i].Name == name && volumes[i].PersistentVolumeClaim != nil {
			return volumes[i].PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}
