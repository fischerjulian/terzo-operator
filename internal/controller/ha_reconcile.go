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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	haPortName                   = "ha"
	probePortName                = "probe"
	haTLSVolumeName              = "ha-tls"
	haTLSMountPath               = "/etc/terzo/ha-tls"
	haCACertKey                  = "ca.crt"
	roleLabelKey                 = "database.terzo.io/role"
	componentLabelKey            = "database.terzo.io/component"
	componentData                = "data"
	componentWitness             = "witness"
	rolePrimaryValue             = "primary"
	roleStandbyValue             = "standby"
	syncModeSync                 = "sync"
	defaultHAPort          int32 = 50052
	defaultProbePort       int32 = 9090
	defaultHAReplicas      int32 = 3
	defaultMinSyncStandbys int32 = 1
	defaultDegradeAfterMs  int64 = 30000
	defaultGroupCommitMs   int64 = 5
	requeueHAPollDelay           = 3 * time.Second
	requeueHAUpgradeDelay        = 2 * time.Second
	reasonHASwitchover           = "HASwitchover"
	reasonHARollingUpgrade       = "HARollingUpgrade"
	reasonHAPrimaryElected       = "HAPrimaryElected"
)

// HARoleProbe mirrors the JSON response from Terzo's `GET /role` endpoint.
type HARoleProbe struct {
	NodeID       uint64          `json:"node_id"`
	StaticRole   string          `json:"static_role"`
	Role         string          `json:"role"`
	RaftState    string          `json:"raft_state"`
	Epoch        int64           `json:"epoch"`
	AppliedLSN   int64           `json:"applied_lsn"`
	FlushedLSN   int64           `json:"flushed_lsn"`
	SyncMode     string          `json:"sync_mode"`
	SyncDegraded bool            `json:"sync_degraded"`
	Ready        bool            `json:"ready"`
	Archive      *HAArchiveProbe `json:"archive,omitempty"`
}

// HARoleProber queries live HA Pods over their internal HTTP probe port and
// triggers controlled zero-downtime switchovers during rolling upgrades.
type HARoleProber interface {
	ProbeRole(ctx context.Context, podIP string, probePort int32) (*HARoleProbe, error)
	TriggerSwitchover(ctx context.Context, podIP string, probePort int32, targetNodeID uint64) error
}

type httpHARoleProber struct {
	client *http.Client
}

func defaultHARoleProber() HARoleProber {
	return &httpHARoleProber{
		client: &http.Client{Timeout: 2 * time.Second},
	}
}

func validatePodHostPort(podIP string, port int32) (string, error) {
	ip := net.ParseIP(strings.TrimSpace(podIP))
	if ip == nil {
		return "", fmt.Errorf("invalid pod IP %q", podIP)
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid probe port %d", port)
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(int(port))), nil
}

func (p *httpHARoleProber) ProbeRole(ctx context.Context, podIP string, probePort int32) (*HARoleProbe, error) {
	hostPort, err := validatePodHostPort(podIP, probePort)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+hostPort+"/role", nil)
	if err != nil {
		return nil, fmt.Errorf("build /role request: %w", err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /role on %s: %w", hostPort, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /role on %s returned status %d", hostPort, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("read /role response: %w", err)
	}
	var out HARoleProbe
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode /role response: %w", err)
	}
	return &out, nil
}

func (p *httpHARoleProber) TriggerSwitchover(ctx context.Context, podIP string, probePort int32, targetNodeID uint64) error {
	hostPort, err := validatePodHostPort(podIP, probePort)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		TargetNodeID uint64 `json:"target_node_id"`
	}{TargetNodeID: targetNodeID})
	if err != nil {
		return fmt.Errorf("encode switchover body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+hostPort+"/switchover", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build /switchover request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("POST /switchover on %s: %w", hostPort, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST /switchover on %s returned %d: %s", hostPort, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (r *TerzoReconciler) haProber() HARoleProber {
	if r.HAProber != nil {
		return r.HAProber
	}
	return defaultHARoleProber()
}

// ---- HA Config Helpers & Validation ----

func isHAEnabled(instance *databasev1alpha1.Terzo) bool {
	return instance.Spec.HighAvailability != nil && instance.Spec.HighAvailability.Enabled
}

func isWitnessEnabled(instance *databasev1alpha1.Terzo) bool {
	return isHAEnabled(instance) &&
		instance.Spec.HighAvailability.Witness != nil &&
		instance.Spec.HighAvailability.Witness.Enabled
}

func haDataReplicas(instance *databasev1alpha1.Terzo) int32 {
	if !isHAEnabled(instance) {
		return 1
	}
	if instance.Spec.HighAvailability.Replicas == 0 {
		return defaultHAReplicas
	}
	return instance.Spec.HighAvailability.Replicas
}

func haPortOf(instance *databasev1alpha1.Terzo) int32 {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.HAPort > 0 {
		return instance.Spec.HighAvailability.HAPort
	}
	return defaultHAPort
}

func haProbePortOf(instance *databasev1alpha1.Terzo) int32 {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.ProbePort > 0 {
		return instance.Spec.HighAvailability.ProbePort
	}
	return defaultProbePort
}

func haSyncModeOf(instance *databasev1alpha1.Terzo) string {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.SyncMode != "" {
		return instance.Spec.HighAvailability.SyncMode
	}
	return syncModeSync
}

func haMinSyncStandbysOf(instance *databasev1alpha1.Terzo) int32 {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.MinSyncStandbys > 0 {
		return instance.Spec.HighAvailability.MinSyncStandbys
	}
	return defaultMinSyncStandbys
}

func haSyncCommitOf(instance *databasev1alpha1.Terzo) string {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.SynchronousCommit != "" {
		return instance.Spec.HighAvailability.SynchronousCommit
	}
	return "flush"
}

func haSyncPolicyOf(instance *databasev1alpha1.Terzo) string {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.SyncPolicy != "" {
		return instance.Spec.HighAvailability.SyncPolicy
	}
	return "strict"
}

func haDegradeAfterMsOf(instance *databasev1alpha1.Terzo) int64 {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.DegradeToAsyncAfterMs > 0 {
		return instance.Spec.HighAvailability.DegradeToAsyncAfterMs
	}
	return defaultDegradeAfterMs
}

func haGroupCommitMsOf(instance *databasev1alpha1.Terzo) int64 {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.GroupCommitMs != nil {
		return *instance.Spec.HighAvailability.GroupCommitMs
	}
	return defaultGroupCommitMs
}

func haAntiAffinityOf(instance *databasev1alpha1.Terzo) string {
	if isHAEnabled(instance) && instance.Spec.HighAvailability.AntiAffinity != "" {
		return instance.Spec.HighAvailability.AntiAffinity
	}
	return "soft"
}

func witnessStatefulSetName(instance *databasev1alpha1.Terzo) string {
	return instance.Name + "-witness"
}

func validateHASpec(instance *databasev1alpha1.Terzo) string {
	if !isHAEnabled(instance) {
		return ""
	}
	dataReplicas := haDataReplicas(instance)
	voters := dataReplicas
	if isWitnessEnabled(instance) {
		voters++
	}
	if dataReplicas < 2 {
		return "spec.highAvailability.replicas must be at least 2 (with witness) or 3 (without witness)"
	}
	if voters < 3 || voters%2 == 0 {
		return fmt.Sprintf("spec.highAvailability requires an odd number of Raft voters >= 3 (got %d data replicas, witness=%t -> %d voters)", dataReplicas, isWitnessEnabled(instance), voters)
	}
	if haSyncModeOf(instance) == syncModeSync && haMinSyncStandbysOf(instance) >= dataReplicas {
		return fmt.Sprintf("spec.highAvailability.minSyncStandbys (%d) must be less than spec.highAvailability.replicas (%d)", haMinSyncStandbysOf(instance), dataReplicas)
	}
	return ""
}

// haPeerList constructs the deterministic `--ha-peers` comma-separated spec for all
// voting Data Pods and optional Witness Pod via stable headless DNS names.
func haPeerList(instance *databasev1alpha1.Terzo) string {
	dataReplicas := haDataReplicas(instance)
	headlessFQDN := fmt.Sprintf("%s.%s.svc.cluster.local", headlessServiceName(instance), instance.Namespace)
	haPort := haPortOf(instance)
	flightPort := flightPortOf(instance)

	peers := make([]string, 0, int(dataReplicas)+1)
	for i := int32(0); i < dataReplicas; i++ {
		nodeID := i + 1
		podHost := fmt.Sprintf("%s-%d.%s", instance.Name, i, headlessFQDN)
		peers = append(peers, fmt.Sprintf("%d=%s:%d|data|100|%s:%d", nodeID, podHost, haPort, podHost, flightPort))
	}
	if isWitnessEnabled(instance) {
		witnessNodeID := dataReplicas + 1
		witnessHost := fmt.Sprintf("%s-0.%s", witnessStatefulSetName(instance), headlessFQDN)
		peers = append(peers, fmt.Sprintf("%d=%s:%d|witness|0", witnessNodeID, witnessHost, haPort))
	}
	return strings.Join(peers, ",")
}

func haDataContainerSpec(instance *databasev1alpha1.Terzo, flightPort int32, useManagedUsers bool) ([]string, []string, []corev1.EnvVar) {
	haPort := haPortOf(instance)
	probePort := haProbePortOf(instance)
	headlessFQDN := fmt.Sprintf("%s.%s.svc.cluster.local", headlessServiceName(instance), instance.Namespace)

	extraFlags := []string{
		flagDBDir, dataMountPath,
		flagFlight, flightAddressFor(instance, flightPort, useManagedUsers),
		"--ha",
		"--ha-listen", fmt.Sprintf("0.0.0.0:%d", haPort),
		"--ha-http", fmt.Sprintf("0.0.0.0:%d", probePort),
		"--ha-role", "data",
		"--sync-mode", haSyncModeOf(instance),
		"--min-sync-standbys", strconv.Itoa(int(haMinSyncStandbysOf(instance))),
		"--sync-commit", haSyncCommitOf(instance),
		"--sync-policy", haSyncPolicyOf(instance),
		"--degrade-after-ms", strconv.FormatInt(haDegradeAfterMsOf(instance), 10),
		"--group-commit-ms", strconv.FormatInt(haGroupCommitMsOf(instance), 10),
	}
	if useManagedUsers {
		extraFlags = append(extraFlags, "--users", "/etc/terzo/users/users.txt")
	}
	if instance.Spec.TLSSecretName != "" {
		extraFlags = append(extraFlags, "--tls-cert", "/etc/terzo/tls/tls.crt", "--tls-key", "/etc/terzo/tls/tls.key")
	}
	if instance.Spec.HighAvailability.TLSSecretName != "" {
		extraFlags = append(extraFlags,
			"--ha-tls-cert", haTLSMountPath+"/tls.crt",
			"--ha-tls-key", haTLSMountPath+"/tls.key",
			"--ha-tls-ca", haTLSMountPath+"/"+haCACertKey,
		)
	}
	if instance.Spec.ObjectStore != nil {
		extraFlags = append(extraFlags,
			"--object-store", instance.Spec.ObjectStore.URL,
			"--cache-dir", "/tmp/terzo-cache",
		)
	}
	extraFlags = appendWorkerClientFlags(instance, extraFlags)
	extraFlags = appendArchiveFlags(instance, extraFlags)
	extraFlags = appendStreamingFlags(instance, extraFlags)

	script := fmt.Sprintf(
		`ORD="${HOSTNAME##*-}"; NODE_ID=$((ORD + 1)); exec /usr/local/bin/terzo --node-id "$NODE_ID" --ha-advertise "${HOSTNAME}.%s:%d" %s`,
		headlessFQDN,
		haPort,
		strings.Join(extraFlags, " "),
	)
	envVars := []corev1.EnvVar{
		{Name: "TERZO_HA_PEERS", Value: haPeerList(instance)},
	}
	return []string{shellBin, shellFlagEC}, []string{script}, envVars
}

func haAffinityFor(instance *databasev1alpha1.Terzo) *corev1.Affinity {
	mode := haAntiAffinityOf(instance)
	if mode == "none" {
		return nil
	}
	matchLabels := map[string]string{
		labelTerzoInstance: instance.Name,
		componentLabelKey:  componentData,
	}
	preferred := []corev1.WeightedPodAffinityTerm{
		{
			Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{MatchLabels: matchLabels},
				TopologyKey:   corev1.LabelTopologyZone,
			},
		},
		{
			Weight: 50,
			PodAffinityTerm: corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{MatchLabels: matchLabels},
				TopologyKey:   corev1.LabelHostname,
			},
		},
	}
	anti := &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: preferred,
	}
	if mode == "hard" {
		anti.RequiredDuringSchedulingIgnoredDuringExecution = []corev1.PodAffinityTerm{
			{
				LabelSelector: &metav1.LabelSelector{MatchLabels: matchLabels},
				TopologyKey:   corev1.LabelHostname,
			},
		}
	}
	return &corev1.Affinity{PodAntiAffinity: anti}
}

func httpProbe(path string, port, initialDelay, period int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   path,
				Port:   intstrFromInt32(port),
				Scheme: corev1.URISchemeHTTP,
			},
		},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
		TimeoutSeconds:      2,
		FailureThreshold:    6,
	}
}

func haStandbyService(instance *databasev1alpha1.Terzo) *corev1.Service {
	labels := labelsFor(instance)
	selector := labelsFor(instance)
	selector[componentLabelKey] = componentData
	selector[roleLabelKey] = roleStandbyValue
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kindService},
		ObjectMeta: metav1.ObjectMeta{Name: readReplicaName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Type:     serviceType(instance),
			Selector: selector,
			Ports:    servicePorts(instance),
		},
	}
}

func desiredPodDisruptionBudget(instance *databasev1alpha1.Terzo) *policyv1.PodDisruptionBudget {
	dataReplicas := haDataReplicas(instance)
	minAvail := dataReplicas/2 + 1
	if isWitnessEnabled(instance) && dataReplicas == 2 {
		minAvail = 1
	}
	minAvailable := intstr.FromInt32(minAvail)
	labels := labelsFor(instance)
	selector := labelsFor(instance)
	selector[componentLabelKey] = componentData
	return &policyv1.PodDisruptionBudget{
		TypeMeta:   metav1.TypeMeta{APIVersion: "policy/v1", Kind: "PodDisruptionBudget"},
		ObjectMeta: metav1.ObjectMeta{Name: instance.Name, Namespace: instance.Namespace, Labels: labels},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable,
			Selector:     &metav1.LabelSelector{MatchLabels: selector},
		},
	}
}

func effectiveWitnessResources(instance *databasev1alpha1.Terzo) corev1.ResourceRequirements {
	var resources corev1.ResourceRequirements
	if instance.Spec.HighAvailability != nil && instance.Spec.HighAvailability.Witness != nil {
		resources = *instance.Spec.HighAvailability.Witness.Resources.DeepCopy()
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
		resources.Limits[corev1.ResourceCPU] = resource.MustParse("250m")
	}
	if _, ok := resources.Limits[corev1.ResourceMemory]; !ok {
		resources.Limits[corev1.ResourceMemory] = resource.MustParse("256Mi")
	}
	return resources
}

func (r *TerzoReconciler) desiredWitnessStatefulSet(instance *databasev1alpha1.Terzo, secretHash string) *appsv1.StatefulSet {
	labels := labelsFor(instance)
	labels[componentLabelKey] = componentWitness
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
	haPort := haPortOf(instance)
	probePort := haProbePortOf(instance)
	witnessNodeID := haDataReplicas(instance) + 1
	headlessFQDN := fmt.Sprintf("%s.%s.svc.cluster.local", headlessServiceName(instance), instance.Namespace)
	advertise := fmt.Sprintf("%s-0.%s:%d", witnessStatefulSetName(instance), headlessFQDN, haPort)

	args := []string{
		flagDBDir, dataMountPath,
		"--ha",
		"--ha-role", "witness",
		"--node-id", strconv.Itoa(int(witnessNodeID)),
		"--ha-listen", fmt.Sprintf("0.0.0.0:%d", haPort),
		"--ha-advertise", advertise,
		"--ha-http", fmt.Sprintf("0.0.0.0:%d", probePort),
		"--ha-peers", haPeerList(instance),
	}
	volumes := []corev1.Volume{{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	mounts := []corev1.VolumeMount{
		{Name: dataVolumeName, MountPath: dataMountPath},
		{Name: tmpVolumeName, MountPath: tmpMountPath},
	}
	if instance.Spec.HighAvailability.TLSSecretName != "" {
		args = append(args,
			"--ha-tls-cert", haTLSMountPath+"/tls.crt",
			"--ha-tls-key", haTLSMountPath+"/tls.key",
			"--ha-tls-ca", haTLSMountPath+"/"+haCACertKey,
		)
		mounts = append(mounts, corev1.VolumeMount{Name: haTLSVolumeName, MountPath: haTLSMountPath, ReadOnly: true})
		volumes = append(volumes, secretVolume(haTLSVolumeName, instance.Spec.HighAvailability.TLSSecretName))
	}

	container := corev1.Container{
		Name:            "terzo-witness",
		Image:           instance.Spec.Image,
		ImagePullPolicy: pullPolicy(instance),
		Args:            args,
		Ports: []corev1.ContainerPort{
			{Name: haPortName, ContainerPort: haPort, Protocol: corev1.ProtocolTCP},
			{Name: probePortName, ContainerPort: probePort, Protocol: corev1.ProtocolTCP},
		},
		Resources: effectiveWitnessResources(instance),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapability}},
			ReadOnlyRootFilesystem:   &readOnlyRoot,
			RunAsNonRoot:             &runAsNonRoot,
			RunAsUser:                &nonRootUser,
			RunAsGroup:               &nonRootUser,
		},
		VolumeMounts:   mounts,
		ReadinessProbe: httpProbe("/readyz", probePort, 3, 3),
		LivenessProbe:  httpProbe("/healthz", probePort, 10, 10),
	}

	return &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsV1APIVersion, Kind: "StatefulSet"},
		ObjectMeta: metav1.ObjectMeta{Name: witnessStatefulSetName(instance), Namespace: instance.Namespace, Labels: labels},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: headlessServiceName(instance),
			Replicas:    &replicas,
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: retentionPolicy(instance),
				WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: &automountToken,
					Affinity:                     haAffinityFor(instance),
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
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: dataVolumeName, Labels: labels},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: instance.Spec.Storage.StorageClassName,
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					}},
				},
			}},
		},
	}
}

// ---- Live Role Probing, Pod Labeling & Zero-Downtime Switchover Rolling Upgrades ----

type haObservedState struct {
	primaryPod    string
	standbyPods   []string
	epoch         int64
	syncDegraded  bool
	upgradeActive bool
	archive       *databasev1alpha1.TerzoArchiveStatus
}

type probedHADataPod struct {
	pod   *corev1.Pod
	probe *HARoleProbe
}

func (r *TerzoReconciler) reconcileHARolesAndUpgrade(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	statefulSet *appsv1.StatefulSet,
) (haObservedState, error) {
	var obs haObservedState

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList,
		client.InNamespace(instance.Namespace),
		client.MatchingLabels{
			labelTerzoInstance: instance.Name,
			componentLabelKey:  componentData,
		},
	); err != nil {
		return obs, fmt.Errorf("list HA data pods: %w", err)
	}

	sort.Slice(podList.Items, func(i, j int) bool {
		return podList.Items[i].Name < podList.Items[j].Name
	})

	probed, primaryPod, primaryProbe := r.probeHADataPods(ctx, instance, podList.Items, &obs)
	if primaryPod != nil && primaryProbe != nil {
		obs.primaryPod = primaryPod.Name
		obs.syncDegraded = primaryProbe.SyncDegraded
		if instance.Status.PrimaryPod != primaryPod.Name || instance.Status.Epoch != primaryProbe.Epoch {
			r.event(instance, corev1.EventTypeNormal, reasonHAPrimaryElected,
				fmt.Sprintf("HA primary is %s at epoch %d", primaryPod.Name, primaryProbe.Epoch))
		}
	}

	standbys, err := r.syncHADataPodRoles(ctx, probed, primaryPod)
	if err != nil {
		return obs, err
	}
	obs.standbyPods = standbys

	upgradeActive, err := r.reconcileHARollingUpgrade(ctx, instance, statefulSet, probed, primaryPod)
	obs.upgradeActive = upgradeActive
	return obs, err
}

func (r *TerzoReconciler) probeHADataPods(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	pods []corev1.Pod,
	obs *haObservedState,
) ([]probedHADataPod, *corev1.Pod, *HARoleProbe) {
	log := logf.FromContext(ctx).WithValues("terzo", instance.Name)
	probePort := haProbePortOf(instance)
	prober := r.haProber()
	probed := make([]probedHADataPod, 0, len(pods))

	var primaryPod *corev1.Pod
	var primaryProbe *HARoleProbe
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" || pod.DeletionTimestamp != nil {
			probed = append(probed, probedHADataPod{pod: pod})
			continue
		}
		info, err := prober.ProbeRole(ctx, pod.Status.PodIP, probePort)
		if err != nil {
			log.V(1).Info("HA /role probe failed", "pod", pod.Name, "error", err.Error())
			probed = append(probed, probedHADataPod{pod: pod})
			continue
		}
		probed = append(probed, probedHADataPod{pod: pod, probe: info})
		mergeHAArchiveProbe(obs, info)
		if info.Epoch > obs.epoch {
			obs.epoch = info.Epoch
		}
		// Pick authoritative Primary: strictly highest epoch with role == "primary".
		if info.Role == rolePrimaryValue && (primaryProbe == nil || info.Epoch > primaryProbe.Epoch) {
			primaryPod = pod
			primaryProbe = info
		}
	}
	return probed, primaryPod, primaryProbe
}

func (r *TerzoReconciler) syncHADataPodRoles(
	ctx context.Context,
	probed []probedHADataPod,
	primaryPod *corev1.Pod,
) ([]string, error) {
	var standbys []string
	for _, entry := range probed {
		desiredRole := ""
		if primaryPod != nil && entry.pod.Name == primaryPod.Name {
			desiredRole = rolePrimaryValue
		} else if entry.probe != nil && entry.probe.Role == roleStandbyValue && entry.probe.Ready {
			desiredRole = roleStandbyValue
			standbys = append(standbys, entry.pod.Name)
		}
		if err := r.syncPodRoleLabel(ctx, entry.pod, desiredRole); err != nil {
			return standbys, err
		}
	}
	sort.Strings(standbys)
	return standbys, nil
}

// reconcileHARollingUpgrade executes controlled zero-downtime `OnDelete` rolling
// upgrades: outdated Standbys are recreated one-by-one first, followed by
// `POST /switchover` on the Primary before recreating the old Primary Pod.
func (r *TerzoReconciler) reconcileHARollingUpgrade(
	ctx context.Context,
	instance *databasev1alpha1.Terzo,
	statefulSet *appsv1.StatefulSet,
	probed []probedHADataPod,
	primaryPod *corev1.Pod,
) (bool, error) {
	updateRev := statefulSet.Status.UpdateRevision
	if updateRev == "" || len(probed) != int(haDataReplicas(instance)) {
		return false, nil
	}

	outdatedStandbys, outdatedPrimary, updatedStandbyNodeID, allPodsReady := classifyHAUpgradePods(probed, primaryPod, updateRev)
	if len(outdatedStandbys) == 0 && outdatedPrimary == nil {
		return false, nil
	}
	if !allPodsReady {
		return true, nil
	}

	log := logf.FromContext(ctx).WithValues("terzo", instance.Name)
	if len(outdatedStandbys) > 0 {
		victim := outdatedStandbys[0]
		log.Info("rolling upgrade: recreating outdated HA standby pod", "pod", victim.Name, "targetRevision", updateRev)
		r.event(instance, corev1.EventTypeNormal, reasonHARollingUpgrade,
			fmt.Sprintf("Recreating outdated HA standby Pod %s for revision %s", victim.Name, updateRev))
		if err := r.Delete(ctx, victim); err != nil {
			return true, fmt.Errorf("delete outdated standby pod %s: %w", victim.Name, err)
		}
		return true, nil
	}
	if outdatedPrimary != nil && outdatedPrimary.Status.PodIP != "" && updatedStandbyNodeID > 0 {
		log.Info("rolling upgrade: triggering zero-downtime switchover before updating primary pod",
			"primaryPod", outdatedPrimary.Name, "targetNodeID", updatedStandbyNodeID)
		if err := r.haProber().TriggerSwitchover(ctx, outdatedPrimary.Status.PodIP, haProbePortOf(instance), updatedStandbyNodeID); err != nil {
			log.Info("switchover attempt deferred; will retry", "primaryPod", outdatedPrimary.Name, "error", err.Error())
		} else {
			r.event(instance, corev1.EventTypeNormal, reasonHASwitchover,
				fmt.Sprintf("Triggered zero-downtime switchover from %s to node %d for revision %s", outdatedPrimary.Name, updatedStandbyNodeID, updateRev))
		}
	}
	return true, nil
}

func classifyHAUpgradePods(
	probed []probedHADataPod,
	primaryPod *corev1.Pod,
	updateRev string,
) ([]*corev1.Pod, *corev1.Pod, uint64, bool) {
	var outdatedStandbys []*corev1.Pod
	var outdatedPrimary *corev1.Pod
	var updatedStandbyNodeID uint64
	allPodsReady := true

	for _, entry := range probed {
		if !isPodReady(entry.pod) || entry.pod.DeletionTimestamp != nil {
			allPodsReady = false
		}
		rev := entry.pod.Labels["controller-revision-hash"]
		isOutdated := rev != "" && rev != updateRev
		if primaryPod != nil && entry.pod.Name == primaryPod.Name {
			if isOutdated {
				outdatedPrimary = entry.pod
			}
			continue
		}
		if isOutdated {
			outdatedStandbys = append(outdatedStandbys, entry.pod)
		} else if entry.probe != nil && entry.probe.Role == roleStandbyValue && entry.probe.Ready && updatedStandbyNodeID == 0 {
			updatedStandbyNodeID = entry.probe.NodeID
		}
	}
	return outdatedStandbys, outdatedPrimary, updatedStandbyNodeID, allPodsReady
}

func (r *TerzoReconciler) syncPodRoleLabel(ctx context.Context, pod *corev1.Pod, desiredRole string) error {
	currentRole := pod.Labels[roleLabelKey]
	if currentRole == desiredRole {
		return nil
	}
	patchBase := pod.DeepCopy()
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if desiredRole == "" {
		delete(pod.Labels, roleLabelKey)
	} else {
		pod.Labels[roleLabelKey] = desiredRole
	}
	if err := r.Patch(ctx, pod, client.MergeFrom(patchBase)); err != nil {
		return fmt.Errorf("patch role label on pod %s: %w", pod.Name, err)
	}
	return nil
}

func isPodReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
