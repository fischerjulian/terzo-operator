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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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
	const testNamespace = "default"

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
		Expect(container.Args).To(ContainElements("--flight", "127.0.0.1:50051", "--server", "127.0.0.1:1234"))
		Expect(statefulSet.Spec.VolumeClaimTemplates).To(HaveLen(1))
		Expect(statefulSet.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String()).To(Equal("20Gi"))
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy).NotTo(BeNil())
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))
		Expect(statefulSet.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))

		clientService := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, clientService)).To(Succeed())
		Expect(clientService.Spec.Ports).To(HaveLen(2))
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
			Spec:       databasev1alpha1.TerzoSpec{Image: "registry.example/terzo:v1", UsersSecretName: "terzo-users"},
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
		users := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secure-users", Namespace: key.Namespace}, Data: map[string][]byte{"users.txt": []byte("alice:hash")}}
		tls := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secure-tls", Namespace: key.Namespace}, Type: corev1.SecretTypeTLS, Data: map[string][]byte{corev1.TLSCertKey: []byte("certificate"), corev1.TLSPrivateKeyKey: []byte("private-key")}}
		Expect(k8sClient.Create(ctx, users)).To(Succeed())
		Expect(k8sClient.Create(ctx, tls)).To(Succeed())
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       databasev1alpha1.TerzoSpec{Image: "registry.example/terzo:v1", UsersSecretName: users.Name, TLSSecretName: tls.Name},
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		statefulSet := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key, statefulSet)).To(Succeed())
		container := statefulSet.Spec.Template.Spec.Containers[0]
		Expect(container.Args).To(ContainElements(
			"--flight", "0.0.0.0:50051",
			"--server", "127.0.0.1:1234",
			"--users", "/etc/terzo/users/users.txt",
			"--tls-cert", "/etc/terzo/tls/tls.crt",
			"--tls-key", "/etc/terzo/tls/tls.key",
		))
		usersMount := findVolumeMount(container.VolumeMounts, usersVolumeName)
		Expect(usersMount).NotTo(BeNil())
		Expect(usersMount.ReadOnly).To(BeTrue())
		tlsMount := findVolumeMount(container.VolumeMounts, tlsVolumeName)
		Expect(tlsMount).NotTo(BeNil())
		Expect(tlsMount.ReadOnly).To(BeTrue())

		current := &databasev1alpha1.Terzo{}
		Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
		Expect(current.Status.FlightEndpoint).To(Equal("grpc+tls://secure.default.svc:50051"))

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		Expect(k8sClient.Delete(ctx, users)).To(Succeed())
		Expect(k8sClient.Delete(ctx, tls)).To(Succeed())
	})

	It("honors Delete PVC retention policy when configured on TerzoStorageSpec", func() {
		Expect(retentionPolicy(&databasev1alpha1.Terzo{})).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))

		key := types.NamespacedName{Name: "ephemeral-pvc", Namespace: testNamespace}
		instance := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: databasev1alpha1.TerzoSpec{
				Image: "registry.example/terzo:v1",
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
})

func findVolumeMount(mounts []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].Name == name {
			return &mounts[i]
		}
	}
	return nil
}
