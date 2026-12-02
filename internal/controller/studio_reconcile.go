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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	componentStudio           = "studio"
	studioPortName            = "http"
	defaultStudioPort   int32 = 8080
	studioTargetAuto          = "auto"
	studioTargetPrimary       = "primary"
	studioTargetReplica       = "replica"
	studioTLSCAVolume         = "tls-ca"
	studioTLSCAMountDir       = "/etc/terzo/tls"
	studioTLSCACertPath       = "/etc/terzo/tls/tls.crt"
	studioHealthPath          = "/api/v1/health"
)

func isStudioEnabled(instance *databasev1alpha1.Terzo) bool {
	return instance.Spec.Studio != nil && instance.Spec.Studio.Enabled
}

func studioDeploymentName(instance *databasev1alpha1.Terzo) string {
	return instance.Name + "-studio"
}

func studioServiceName(instance *databasev1alpha1.Terzo) string {
	return instance.Name + "-studio"
}

func studioPortOf(instance *databasev1alpha1.Terzo) int32 {
	if instance.Spec.Studio != nil && instance.Spec.Studio.Port > 0 {
		return instance.Spec.Studio.Port
	}
	return defaultStudioPort
}

func studioReadOnly(instance *databasev1alpha1.Terzo) bool {
	if instance.Spec.Studio == nil || instance.Spec.Studio.ReadOnly == nil {
		return true
	}
	return *instance.Spec.Studio.ReadOnly
}

func studioServiceType(instance *databasev1alpha1.Terzo) corev1.ServiceType {
	if instance.Spec.Studio != nil && instance.Spec.Studio.Service.Type != "" {
		return instance.Spec.Studio.Service.Type
	}
	return corev1.ServiceTypeClusterIP
}

func studioLabelsFor(instance *databasev1alpha1.Terzo) map[string]string {
	labels := labelsFor(instance)
	labels[componentLabelKey] = componentStudio
	return labels
}

func validateStudioSpec(instance *databasev1alpha1.Terzo) string {
	if !isStudioEnabled(instance) {
		return ""
	}
	if instance.Spec.Studio.Image == "" {
		return "spec.studio.enabled requires spec.studio.image to be set"
	}
	target := instance.Spec.Studio.TargetEndpoint
	if target == studioTargetReplica && !isHAEnabled(instance) && wantReadReplicas(instance) == 0 {
		return "spec.studio.targetEndpoint=replica requires spec.readReplicas > 0 or spec.highAvailability.enabled"
	}
	return ""
}

func studioFlightURI(instance *databasev1alpha1.Terzo) string {
	flightPort := flightPortOf(instance)
	target := studioTargetAuto
	if instance.Spec.Studio != nil && instance.Spec.Studio.TargetEndpoint != "" {
		target = instance.Spec.Studio.TargetEndpoint
	}
	hasReplicaSvc := isHAEnabled(instance) || wantReadReplicas(instance) > 0
	svcName := instance.Name
	if target == studioTargetReplica || (target == studioTargetAuto && hasReplicaSvc) {
		svcName = readReplicaName(instance)
	}
	return fmt.Sprintf("%s://%s.%s.svc:%d", flightScheme(instance), svcName, instance.Namespace, flightPort)
}

func studioEndpoint(instance *databasev1alpha1.Terzo) string {
	if !isStudioEnabled(instance) {
		return ""
	}
	return fmt.Sprintf("http://%s.%s.svc:%d", studioServiceName(instance), instance.Namespace, studioPortOf(instance))
}

func studioLLMCredentialsSecretName(instance *databasev1alpha1.Terzo) string {
	if !isStudioEnabled(instance) || instance.Spec.Studio.LLM == nil {
		return ""
	}
	return instance.Spec.Studio.LLM.CredentialsSecretName
}

func effectiveStudioResources(instance *databasev1alpha1.Terzo) corev1.ResourceRequirements {
	var resources corev1.ResourceRequirements
	if instance.Spec.Studio != nil {
		resources = *instance.Spec.Studio.Resources.DeepCopy()
	}
	if resources.Requests == nil {
		resources.Requests = corev1.ResourceList{}
	}
	if resources.Limits == nil {
		resources.Limits = corev1.ResourceList{}
	}
	if _, ok := resources.Requests[corev1.ResourceCPU]; !ok {
		resources.Requests[corev1.ResourceCPU] = resource.MustParse("50m")
	}
	if _, ok := resources.Requests[corev1.ResourceMemory]; !ok {
		resources.Requests[corev1.ResourceMemory] = resource.MustParse("64Mi")
	}
	if _, ok := resources.Limits[corev1.ResourceCPU]; !ok {
		resources.Limits[corev1.ResourceCPU] = resource.MustParse("500m")
	}
	if _, ok := resources.Limits[corev1.ResourceMemory]; !ok {
		resources.Limits[corev1.ResourceMemory] = resource.MustParse("256Mi")
	}
	return resources
}

func (r *TerzoReconciler) desiredStudioService(instance *databasev1alpha1.Terzo) *corev1.Service {
	labels := studioLabelsFor(instance)
	port := studioPortOf(instance)
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kindService},
		ObjectMeta: metav1.ObjectMeta{Name: studioServiceName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Type:     studioServiceType(instance),
			Selector: labels,
			Ports: []corev1.ServicePort{
				{Name: studioPortName, Port: port, Protocol: corev1.ProtocolTCP},
			},
		},
	}
}

func (r *TerzoReconciler) desiredStudioDeployment(instance *databasev1alpha1.Terzo, secretHash string) *appsv1.Deployment {
	labels := studioLabelsFor(instance)
	var podAnnotations map[string]string
	if secretHash != "" {
		podAnnotations = map[string]string{secretHashAnnotation: secretHash}
	}
	replicas := int32(1)
	if instance.Spec.Suspended {
		replicas = 0
	}
	nonRootUser := int64(65532)
	readOnlyRoot := true
	allowPrivilegeEscalation := false
	runAsNonRoot := true
	fsGroupChangePolicy := corev1.FSGroupChangeOnRootMismatch
	automountToken := false
	terminationGracePeriod := int64(15)
	port := studioPortOf(instance)

	args := []string{
		"--listen", fmt.Sprintf("0.0.0.0:%d", port),
		flagFlight, studioFlightURI(instance),
	}
	if studioReadOnly(instance) {
		args = append(args, "--read-only")
	}
	if instance.Spec.Studio.MaxRows != nil {
		args = append(args, "--max-rows", fmt.Sprintf("%d", *instance.Spec.Studio.MaxRows))
	}

	var envFrom []corev1.EnvFromSource
	if llm := instance.Spec.Studio.LLM; llm != nil {
		if llm.Provider != "" {
			args = append(args, "--llm-provider", llm.Provider)
		}
		if llm.Model != "" {
			args = append(args, "--llm-model", llm.Model)
		}
		if llm.Endpoint != "" {
			args = append(args, "--llm-endpoint", llm.Endpoint)
		}
		if llm.CredentialsSecretName != "" {
			envFrom = append(envFrom, corev1.EnvFromSource{
				SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: llm.CredentialsSecretName},
				},
			})
		}
	}

	volumes := []corev1.Volume{
		{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	mounts := []corev1.VolumeMount{
		{Name: tmpVolumeName, MountPath: tmpMountPath},
	}

	// Security boundary (T-0004): mount ONLY tls.crt (public CA/cert) when Flight TLS
	// is enabled so Studio validates grpc+tls:// without ever receiving tls.key or users.txt.
	if instance.Spec.TLSSecretName != "" {
		args = append(args, "--tls-ca", studioTLSCACertPath)
		mounts = append(mounts, corev1.VolumeMount{
			Name:      studioTLSCAVolume,
			MountPath: studioTLSCAMountDir,
			ReadOnly:  true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: studioTLSCAVolume,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: instance.Spec.TLSSecretName,
					Items: []corev1.KeyToPath{
						{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
					},
				},
			},
		})
	}

	container := corev1.Container{
		Name:            "terzo-studio",
		Image:           instance.Spec.Studio.Image,
		ImagePullPolicy: pullPolicy(instance),
		Args:            args,
		EnvFrom:         envFrom,
		Ports: []corev1.ContainerPort{
			{Name: studioPortName, ContainerPort: port, Protocol: corev1.ProtocolTCP},
		},
		Resources: effectiveStudioResources(instance),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapability}},
			ReadOnlyRootFilesystem:   &readOnlyRoot,
			RunAsNonRoot:             &runAsNonRoot,
			RunAsUser:                &nonRootUser,
			RunAsGroup:               &nonRootUser,
		},
		VolumeMounts:   mounts,
		ReadinessProbe: httpProbe(studioHealthPath, port, 3, 5),
		LivenessProbe:  httpProbe(studioHealthPath, port, 15, 10),
	}

	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsV1APIVersion, Kind: kindDeployment},
		ObjectMeta: metav1.ObjectMeta{Name: studioDeploymentName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: &automountToken,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:        &runAsNonRoot,
						RunAsUser:           &nonRootUser,
						RunAsGroup:          &nonRootUser,
						FSGroup:             &nonRootUser,
						FSGroupChangePolicy: &fsGroupChangePolicy,
						SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers:                    []corev1.Container{container},
					Volumes:                       volumes,
					TerminationGracePeriodSeconds: &terminationGracePeriod,
				},
			},
		},
	}
}

func (r *TerzoReconciler) cleanupDisabledStudio(ctx context.Context, instance *databasev1alpha1.Terzo) error {
	dep := &appsv1.Deployment{}
	depKey := types.NamespacedName{Namespace: instance.Namespace, Name: studioDeploymentName(instance)}
	if err := r.Get(ctx, depKey, dep); err == nil {
		if metav1.IsControlledBy(dep, instance) {
			if delErr := r.Delete(ctx, dep); delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("delete disabled Studio Deployment %s: %w", depKey, delErr)
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("read Studio Deployment %s: %w", depKey, err)
	}

	svc := &corev1.Service{}
	svcKey := types.NamespacedName{Namespace: instance.Namespace, Name: studioServiceName(instance)}
	if err := r.Get(ctx, svcKey, svc); err == nil {
		if metav1.IsControlledBy(svc, instance) {
			if delErr := r.Delete(ctx, svc); delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("delete disabled Studio Service %s: %w", svcKey, delErr)
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("read Studio Service %s: %w", svcKey, err)
	}
	return nil
}

func (r *TerzoReconciler) observeStudioReady(ctx context.Context, instance *databasev1alpha1.Terzo) (bool, error) {
	if !isStudioEnabled(instance) || instance.Spec.Suspended {
		return false, nil
	}
	dep := &appsv1.Deployment{}
	depKey := types.NamespacedName{Namespace: instance.Namespace, Name: studioDeploymentName(instance)}
	if err := r.Get(ctx, depKey, dep); err != nil {
		return false, fmt.Errorf("read reconciled Studio Deployment: %w", err)
	}
	return dep.Status.ObservedGeneration >= dep.Generation && dep.Status.ReadyReplicas >= 1, nil
}
