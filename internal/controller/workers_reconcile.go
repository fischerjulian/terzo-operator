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
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	componentWorker  = "worker"
	flagWorkersDNS   = "--workers-dns"
	flagWorkerTLSCA  = "--worker-tls-ca"
	flagWorkerTLSCrt = "--worker-tls-cert"
	flagWorkerTLSKey = "--worker-tls-key"
)

func wantWorkers(instance *databasev1alpha1.Terzo) int32 {
	if instance.Spec.Workers == nil || instance.Spec.Workers.Replicas <= 0 {
		return 0
	}
	return instance.Spec.Workers.Replicas
}

func workersDeploymentName(instance *databasev1alpha1.Terzo) string {
	return instance.Name + "-workers"
}

func workersHeadlessServiceName(instance *databasev1alpha1.Terzo) string {
	return instance.Name + "-workers-headless"
}

func workersDNSAddress(instance *databasev1alpha1.Terzo) string {
	return fmt.Sprintf(
		"%s.%s.svc.cluster.local:%d",
		workersHeadlessServiceName(instance),
		instance.Namespace,
		flightPortOf(instance),
	)
}

func workerLabelsFor(instance *databasev1alpha1.Terzo) map[string]string {
	labels := labelsFor(instance)
	labels[componentLabelKey] = componentWorker
	return labels
}

func appendWorkerClientFlags(instance *databasev1alpha1.Terzo, args []string) []string {
	if wantWorkers(instance) == 0 {
		return args
	}
	args = append(args, flagWorkersDNS, workersDNSAddress(instance))
	if instance.Spec.TLSSecretName != "" {
		args = append(args,
			flagWorkerTLSCA, "/etc/terzo/tls/tls.crt",
			flagWorkerTLSCrt, "/etc/terzo/tls/tls.crt",
			flagWorkerTLSKey, "/etc/terzo/tls/tls.key",
		)
	}
	return args
}

func effectiveWorkerResources(instance *databasev1alpha1.Terzo) corev1.ResourceRequirements {
	if instance.Spec.Workers != nil &&
		(len(instance.Spec.Workers.Resources.Requests) > 0 || len(instance.Spec.Workers.Resources.Limits) > 0) {
		return *instance.Spec.Workers.Resources.DeepCopy()
	}
	return effectiveResources(instance)
}

func (r *TerzoReconciler) desiredWorkersHeadlessService(instance *databasev1alpha1.Terzo) *corev1.Service {
	labels := workerLabelsFor(instance)
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kindService},
		ObjectMeta: metav1.ObjectMeta{Name: workersHeadlessServiceName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			ClusterIP:                corev1.ClusterIPNone,
			ClusterIPs:               []string{corev1.ClusterIPNone},
			PublishNotReadyAddresses: false,
			Selector:                 labels,
			Ports:                    servicePorts(instance),
		},
	}
}

func (r *TerzoReconciler) desiredWorkersDeployment(instance *databasev1alpha1.Terzo, secretHash string, useManagedUsers bool) *appsv1.Deployment {
	labels := workerLabelsFor(instance)
	var podAnnotations map[string]string
	if secretHash != "" {
		podAnnotations = map[string]string{secretHashAnnotation: secretHash}
	}
	replicas := wantWorkers(instance)
	if instance.Spec.Suspended {
		replicas = 0
	}
	nonRootUser := int64(65532)
	readOnlyRoot := true
	allowPrivilegeEscalation := false
	runAsNonRoot := true
	fsGroupChangePolicy := corev1.FSGroupChangeOnRootMismatch
	automountToken := false
	terminationGracePeriod := int64(30)
	flightPort := flightPortOf(instance)

	args := []string{
		flagDBDir, dataMountPath,
		"--role", "worker",
		flagFlight, flightAddressFor(instance, flightPort, useManagedUsers),
	}
	var envVars []corev1.EnvVar
	var envFrom []corev1.EnvFromSource
	if instance.Spec.ObjectStore != nil {
		args = append(args,
			"--object-store", instance.Spec.ObjectStore.URL,
			"--cache-dir", "/tmp/terzo-cache",
		)
		envVars, envFrom = objectStoreEnv(instance.Spec.ObjectStore)
	}

	volumes := []corev1.Volume{
		{Name: dataVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	mounts := []corev1.VolumeMount{
		{Name: dataVolumeName, MountPath: dataMountPath},
		{Name: tmpVolumeName, MountPath: tmpMountPath},
	}
	if useManagedUsers {
		args = append(args, "--users", "/etc/terzo/users/users.txt")
		mounts = append(mounts, corev1.VolumeMount{Name: usersVolumeName, MountPath: usersMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(usersVolumeName, managedUsersSecretName(instance.Name)))
	}
	if instance.Spec.TLSSecretName != "" {
		args = append(args,
			"--tls-cert", "/etc/terzo/tls/tls.crt",
			"--tls-key", "/etc/terzo/tls/tls.key",
		)
		mounts = append(mounts, corev1.VolumeMount{Name: tlsVolumeName, MountPath: tlsMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(tlsVolumeName, instance.Spec.TLSSecretName))
	}

	container := corev1.Container{
		Name:            "terzo-worker",
		Image:           instance.Spec.Image,
		ImagePullPolicy: pullPolicy(instance),
		Args:            args,
		Env:             envVars,
		EnvFrom:         envFrom,
		Ports: []corev1.ContainerPort{
			{Name: flightPortName, ContainerPort: flightPort, Protocol: corev1.ProtocolTCP},
		},
		Resources: effectiveWorkerResources(instance),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapability}},
			ReadOnlyRootFilesystem:   &readOnlyRoot,
			RunAsNonRoot:             &runAsNonRoot,
			RunAsUser:                &nonRootUser,
			RunAsGroup:               &nonRootUser,
		},
		VolumeMounts:   mounts,
		ReadinessProbe: tcpProbe(flightPort, 5, 5),
		LivenessProbe:  tcpProbe(flightPort, 15, 10),
	}

	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsV1APIVersion, Kind: kindDeployment},
		ObjectMeta: metav1.ObjectMeta{Name: workersDeploymentName(instance), Namespace: instance.Namespace, Labels: labels},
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
