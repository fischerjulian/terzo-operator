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
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const unitStudioImage = "ghcr.io/fischerjulian/terzo-studio:v1"

func assertStudioDeploymentSecurity(t *testing.T, dep *appsv1.Deployment, usersSecretName, tlsSecretName, llmSecretName string) {
	t.Helper()
	c := dep.Spec.Template.Spec.Containers[0]
	wantFlight := "grpc+tls://studio-terzo-ro.default.svc:50051"
	joinedArgs := strings.Join(c.Args, " ")
	for _, snippet := range []string{
		"--listen 0.0.0.0:8080",
		"--flight " + wantFlight,
		"--read-only",
		"--max-rows 50000",
		"--tls-ca /etc/terzo/tls/tls.crt",
		"--llm-provider gemini",
		"--llm-model gemini-2.5-flash",
		"--llm-endpoint https://llm.internal",
	} {
		if !strings.Contains(joinedArgs, snippet) {
			t.Fatalf("Studio args missing %q: %s", snippet, joinedArgs)
		}
	}
	if len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef == nil || c.EnvFrom[0].SecretRef.Name != llmSecretName {
		t.Fatalf("Studio EnvFrom = %+v, want SecretRef %q", c.EnvFrom, llmSecretName)
	}
	foundTLSCA := false
	for _, vol := range dep.Spec.Template.Spec.Volumes {
		if vol.Secret == nil {
			continue
		}
		if vol.Secret.SecretName == usersSecretName {
			t.Fatalf("Studio must NEVER mount usersSecretName %q", usersSecretName)
		}
		if vol.Secret.SecretName == tlsSecretName {
			foundTLSCA = true
			if len(vol.Secret.Items) != 1 || vol.Secret.Items[0].Key != corev1.TLSCertKey || vol.Secret.Items[0].Path != corev1.TLSCertKey {
				t.Fatalf("Studio TLS volume must project ONLY tls.crt, got items: %+v", vol.Secret.Items)
			}
		}
	}
	if !foundTLSCA {
		t.Fatalf("Studio Deployment missing tls-ca Secret volume for %q", tlsSecretName)
	}
	if c.SecurityContext == nil || !*c.SecurityContext.RunAsNonRoot || !*c.SecurityContext.ReadOnlyRootFilesystem ||
		*c.SecurityContext.AllowPrivilegeEscalation || !slices.Contains(c.SecurityContext.Capabilities.Drop, corev1.Capability(dropAllCapability)) {
		t.Fatalf("Studio container violates restricted PSS: %+v", c.SecurityContext)
	}
	if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != studioHealthPath {
		t.Fatalf("Studio readinessProbe must check %s, got %+v", studioHealthPath, c.ReadinessProbe)
	}
}

func testUnitTerzoStudioLifecycleAndSecurity(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	key := types.NamespacedName{Name: "studio-terzo", Namespace: unitNamespace}
	usersSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "studio-users", Namespace: unitNamespace, UID: "uid-u1"},
		Data:       map[string][]byte{usersSecretKey: []byte("admin:hash")},
	}
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "studio-tls", Namespace: unitNamespace, UID: "uid-t1"},
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("CERT-PEM"),
			corev1.TLSPrivateKeyKey: []byte("KEY-PEM"),
		},
	}
	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "studio-llm", Namespace: unitNamespace, UID: "uid-l1"},
		Data:       map[string][]byte{"TERZO_LLM_API_KEY": []byte("")}, // intentionally empty first
	}
	mustNoErr(t, cl.Create(ctx, usersSecret))
	mustNoErr(t, cl.Create(ctx, tlsSecret))
	mustNoErr(t, cl.Create(ctx, llmSecret))

	// 1. Validation: studio enabled without image is rejected before creating resources.
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			UsersSecretName: usersSecret.Name,
			TLSSecretName:   tlsSecret.Name,
			Studio: &databasev1alpha1.TerzoStudioSpec{
				Enabled: true,
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)

	var current databasev1alpha1.Terzo
	mustNoErr(t, cl.Get(ctx, key, &current))
	if current.Status.Phase != databasev1alpha1.TerzoPhaseDegraded {
		t.Fatalf("missing studio image: phase = %s, want Degraded", current.Status.Phase)
	}

	// 2. Validation: targetEndpoint=replica without readReplicas or HA is rejected.
	current.Spec.Studio.Image = unitStudioImage
	current.Spec.Studio.TargetEndpoint = studioTargetReplica
	current.Generation = 2
	mustNoErr(t, cl.Update(ctx, &current))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, key, &current))
	if current.Status.Phase != databasev1alpha1.TerzoPhaseDegraded {
		t.Fatalf("replica target without replicas: phase = %s, want Degraded", current.Status.Phase)
	}

	// 3. Validation: empty LLM credentials secret is rejected before deploying.
	replicas := int32(2)
	maxRows := int32(50000)
	current.Spec.ReadReplicas = &replicas
	current.Spec.ObjectStore = &databasev1alpha1.TerzoObjectStoreSpec{URL: "s3://bucket/studio"}
	current.Spec.Studio.TargetEndpoint = studioTargetAuto
	current.Spec.Studio.MaxRows = &maxRows
	current.Spec.Studio.Service.Type = corev1.ServiceTypeNodePort
	current.Spec.Studio.LLM = &databasev1alpha1.TerzoStudioLLMSpec{
		Provider:              "gemini",
		Model:                 "gemini-2.5-flash",
		Endpoint:              "https://llm.internal",
		CredentialsSecretName: llmSecret.Name,
	}
	current.Generation = 3
	mustNoErr(t, cl.Update(ctx, &current))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)
	mustNoErr(t, cl.Get(ctx, key, &current))
	if current.Status.Phase != databasev1alpha1.TerzoPhaseDegraded {
		t.Fatalf("empty LLM secret: phase = %s, want Degraded", current.Status.Phase)
	}

	// Populate LLM secret key -> reconcile succeeds and deploys owned Studio Deployment & Service.
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: llmSecret.Name}, llmSecret))
	llmSecret.Data["TERZO_LLM_API_KEY"] = []byte("secret-token-v1")
	mustNoErr(t, cl.Update(ctx, llmSecret))

	reqs := reconciler.requestsForSecret(ctx, llmSecret)
	if len(reqs) != 1 || reqs[0].NamespacedName != key {
		t.Fatalf("requestsForSecret(llmSecret) = %+v, want [%s]", reqs, key)
	}

	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	studioSvc := &corev1.Service{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: studioServiceName(&current)}, studioSvc))
	if studioSvc.Spec.Type != corev1.ServiceTypeNodePort || len(studioSvc.Spec.Ports) != 1 || studioSvc.Spec.Ports[0].Port != defaultStudioPort {
		t.Fatalf("unexpected Studio Service: %+v", studioSvc.Spec)
	}

	studioDep := &appsv1.Deployment{}
	studioDepKey := types.NamespacedName{Namespace: unitNamespace, Name: studioDeploymentName(&current)}
	mustNoErr(t, cl.Get(ctx, studioDepKey, studioDep))
	if studioDep.Spec.Replicas == nil || *studioDep.Spec.Replicas != 1 {
		t.Fatalf("Studio replicas = %v, want 1", studioDep.Spec.Replicas)
	}
	initialHash := studioDep.Spec.Template.Annotations[secretHashAnnotation]
	if initialHash == "" {
		t.Fatalf("expected non-empty %s annotation on Studio Deployment", secretHashAnnotation)
	}

	assertStudioDeploymentSecurity(t, studioDep, usersSecret.Name, tlsSecret.Name, llmSecret.Name)

	// 4. Mark primary StatefulSet and Studio Deployment ready -> status.StudioReady=true & StudioEndpoint populated.
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	sts.Generation = 1
	sts.Status.ObservedGeneration = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	sts.Status.CurrentRevision = unitRev1
	sts.Status.UpdateRevision = unitRev1
	mustNoErr(t, cl.Status().Update(ctx, sts))

	studioDep.Generation = 1
	studioDep.Status.ObservedGeneration = 1
	studioDep.Status.ReadyReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, studioDep))

	mustReconcile(t, reconciler, key, 0)
	mustNoErr(t, cl.Get(ctx, key, &current))
	if !current.Status.StudioReady {
		t.Fatalf("expected status.StudioReady=true, got false")
	}
	if current.Status.StudioEndpoint != "http://studio-terzo-studio.default.svc:8080" {
		t.Fatalf("status.StudioEndpoint = %q, want http://studio-terzo-studio.default.svc:8080", current.Status.StudioEndpoint)
	}

	// 5. LLM Secret rotation updates database.terzo.io/secret-hash on Studio Deployment.
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: llmSecret.Name}, llmSecret))
	llmSecret.Data["TERZO_LLM_API_KEY"] = []byte("secret-token-v2")
	mustNoErr(t, cl.Update(ctx, llmSecret))
	mustReconcile(t, reconciler, key, 0)
	mustNoErr(t, cl.Get(ctx, studioDepKey, studioDep))
	if studioDep.Spec.Template.Annotations[secretHashAnnotation] == initialHash {
		t.Fatalf("expected secret-hash rotation after LLM Secret update, remained %q", initialHash)
	}

	// 6. Explicit primary target + readOnly=false + custom port + custom resources.
	readOnlyFalse := false
	current.Spec.Studio.TargetEndpoint = studioTargetPrimary
	current.Spec.Studio.ReadOnly = &readOnlyFalse
	current.Spec.Studio.Port = 9080
	current.Spec.Studio.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	current.Generation = 4
	mustNoErr(t, cl.Update(ctx, &current))
	mustReconcile(t, reconciler, key, 0)
	mustNoErr(t, cl.Get(ctx, studioDepKey, studioDep))
	c := studioDep.Spec.Template.Spec.Containers[0]
	joinedArgs := strings.Join(c.Args, " ")
	if !strings.Contains(joinedArgs, "--flight grpc+tls://studio-terzo.default.svc:50051") {
		t.Fatalf("primary target override failed: %s", joinedArgs)
	}
	if strings.Contains(joinedArgs, "--read-only") {
		t.Fatalf("readOnly=false must omit --read-only flag: %s", joinedArgs)
	}

	// 7. Suspend scales Studio Deployment to 0 and marks StudioReady=false.
	mustNoErr(t, cl.Get(ctx, key, &current))
	current.Spec.Suspended = true
	current.Generation = 5
	mustNoErr(t, cl.Update(ctx, &current))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, studioDepKey, studioDep))
	if studioDep.Spec.Replicas == nil || *studioDep.Spec.Replicas != 0 {
		t.Fatalf("suspended Studio replicas = %v, want 0", studioDep.Spec.Replicas)
	}
	mustNoErr(t, cl.Get(ctx, key, &current))
	if current.Status.StudioReady {
		t.Fatalf("suspended StudioReady = true, want false")
	}

	// 8. Disabling spec.studio cleanly deletes owned Deployment and Service and clears status.
	current.Spec.Suspended = false
	current.Spec.Studio.Enabled = false
	current.Generation = 6
	mustNoErr(t, cl.Update(ctx, &current))
	mustReconcile(t, reconciler, key, 0)
	if err := cl.Get(ctx, studioDepKey, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected disabled Studio Deployment to be deleted, err=%v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: unitNamespace, Name: studioServiceName(&current)}, &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected disabled Studio Service to be deleted, err=%v", err)
	}
	mustNoErr(t, cl.Get(ctx, key, &current))
	if current.Status.StudioEndpoint != "" || current.Status.StudioReady {
		t.Fatalf("expected cleared Studio status after disable, got endpoint=%q ready=%v", current.Status.StudioEndpoint, current.Status.StudioReady)
	}
}
