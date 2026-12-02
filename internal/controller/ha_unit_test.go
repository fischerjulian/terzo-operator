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
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	unitHA3Pod0 = "ha-3-0"
	unitHA3Pod1 = "ha-3-1"
	unitHA3Pod2 = "ha-3-2"
)

type switchoverCall struct {
	podIP        string
	probePort    int32
	targetNodeID uint64
}

type fakeHARoleProber struct {
	mu            sync.Mutex
	probes        map[string]*HARoleProbe
	probeErrs     map[string]error
	switchoverErr error
	switchovers   []switchoverCall
}

func newFakeHARoleProber() *fakeHARoleProber {
	return &fakeHARoleProber{
		probes:    map[string]*HARoleProbe{},
		probeErrs: map[string]error{},
	}
}

func (f *fakeHARoleProber) ProbeRole(_ context.Context, podIP string, _ int32) (*HARoleProbe, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.probeErrs[podIP]; ok {
		return nil, err
	}
	p, ok := f.probes[podIP]
	if !ok {
		return nil, errors.New("probe not configured for " + podIP)
	}
	cp := *p
	return &cp, nil
}

func (f *fakeHARoleProber) TriggerSwitchover(_ context.Context, podIP string, probePort int32, targetNodeID uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switchovers = append(f.switchovers, switchoverCall{
		podIP:        podIP,
		probePort:    probePort,
		targetNodeID: targetNodeID,
	})
	return f.switchoverErr
}

func makeHADataPod(instanceName, podName, podIP, revision string, ready bool) *corev1.Pod {
	condStatus := corev1.ConditionFalse
	if ready {
		condStatus = corev1.ConditionTrue
	}
	labels := map[string]string{
		labelTerzoInstance: instanceName,
		componentLabelKey:  componentData,
	}
	if revision != "" {
		labels["controller-revision-hash"] = revision
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: unitNamespace,
			Labels:    labels,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: podIP,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: condStatus},
			},
		},
	}
}

func testUnitHAHTTPProber(t *testing.T) {
	ctx := context.Background()

	r := &TerzoReconciler{}
	if r.haProber() == nil {
		t.Fatalf("expected non-nil default HARoleProber")
	}

	var (
		roleStatus       = http.StatusOK
		roleBody         = `{"node_id":1,"static_role":"data","role":"primary","raft_state":"Leader","epoch":4,"applied_lsn":42,"flushed_lsn":42,"sync_mode":"sync","sync_degraded":false,"ready":true}`
		switchoverStatus = http.StatusOK
		gotTargetNodeID  uint64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/role":
			w.WriteHeader(roleStatus)
			_, _ = w.Write([]byte(roleBody))
		case "/switchover":
			var body struct {
				TargetNodeID uint64 `json:"target_node_id"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			gotTargetNodeID = body.TargetNodeID
			w.WriteHeader(switchoverStatus)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	mustNoErr(t, err)
	portNum, err := strconv.Atoi(portStr)
	mustNoErr(t, err)
	port := int32(portNum)

	prober := defaultHARoleProber()

	got, err := prober.ProbeRole(ctx, host, port)
	mustNoErr(t, err)
	if got.NodeID != 1 || got.Role != rolePrimaryValue || got.Epoch != 4 || got.AppliedLSN != 42 || !got.Ready {
		t.Fatalf("unexpected /role probe result: %+v", got)
	}

	roleStatus = http.StatusServiceUnavailable
	if _, err := prober.ProbeRole(ctx, host, port); err == nil {
		t.Fatalf("expected error on 503 /role response")
	}
	roleStatus = http.StatusOK
	roleBody = `{not-json`
	if _, err := prober.ProbeRole(ctx, host, port); err == nil {
		t.Fatalf("expected JSON decode error on malformed /role response")
	}
	if _, err := prober.ProbeRole(ctx, "not-an-ip", port); err == nil {
		t.Fatalf("expected error on invalid pod IP")
	}
	if _, err := prober.ProbeRole(ctx, host, 0); err == nil {
		t.Fatalf("expected error on invalid probe port 0")
	}

	mustNoErr(t, prober.TriggerSwitchover(ctx, host, port, 2))
	if gotTargetNodeID != 2 {
		t.Fatalf("expected target_node_id=2 in switchover request, got %d", gotTargetNodeID)
	}
	switchoverStatus = http.StatusConflict
	if err := prober.TriggerSwitchover(ctx, host, port, 3); err == nil {
		t.Fatalf("expected error on 409 /switchover response")
	}
	if err := prober.TriggerSwitchover(ctx, "invalid-ip", port, 3); err == nil {
		t.Fatalf("expected error on invalid IP in TriggerSwitchover")
	}
}

func testUnitHA3PodLifecycleFailoverAndUpgrade(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(100)
	prober := newFakeHARoleProber()
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		HAProber: prober,
	}

	key, haTLSSecret := createUnitHA3Cluster(t, ctx, cl)
	mustReconcile(t, reconciler, key, requeueHAPollDelay)
	assertUnitHA3Resources(t, ctx, cl, key)

	pods := []*corev1.Pod{
		makeHADataPod(key.Name, unitHA3Pod0, "10.0.0.10", unitRev1, true),
		makeHADataPod(key.Name, unitHA3Pod1, "10.0.0.11", unitRev1, true),
		makeHADataPod(key.Name, unitHA3Pod2, "10.0.0.12", unitRev1, true),
	}
	for _, p := range pods {
		mustNoErr(t, cl.Create(ctx, p))
	}
	assertUnitHAWatchMappers(t, ctx, reconciler, key, pods[0], haTLSSecret)

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 3
	sts.Status.ReadyReplicas = 3
	sts.Status.UpdatedReplicas = 3
	sts.Status.CurrentRevision = unitRev1
	sts.Status.UpdateRevision = unitRev1
	mustNoErr(t, cl.Status().Update(ctx, sts))

	prober.probes["10.0.0.10"] = &HARoleProbe{NodeID: 1, Role: rolePrimaryValue, Epoch: 1, Ready: true}
	prober.probes["10.0.0.11"] = &HARoleProbe{NodeID: 2, Role: roleStandbyValue, Epoch: 1, Ready: true}
	prober.probes["10.0.0.12"] = &HARoleProbe{NodeID: 3, Role: roleStandbyValue, Epoch: 1, Ready: true}

	_ = drainEvents(recorder)
	mustReconcile(t, reconciler, key, requeueHAPollDelay)
	assertUnitHA3ReadyAndFailover(t, ctx, cl, reconciler, recorder, prober, key)
	assertUnitHA3ZeroDowntimeUpgrade(t, ctx, cl, reconciler, recorder, prober, key)
}

func createUnitHA3Cluster(t *testing.T, ctx context.Context, cl client.Client) (types.NamespacedName, *corev1.Secret) {
	t.Helper()
	usersSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ha3-users", Namespace: unitNamespace, UID: "uid-ha3-users"},
		Data:       map[string][]byte{usersSecretKey: []byte("admin:hash")},
	}
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ha3-tls", Namespace: unitNamespace, UID: "uid-ha3-tls"},
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")},
	}
	haTLSSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ha3-raft-tls", Namespace: unitNamespace, UID: "uid-ha3-raft-tls"},
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("ha-cert"),
			corev1.TLSPrivateKeyKey: []byte("ha-key"),
			haCACertKey:             []byte("ha-ca"),
		},
	}
	mustNoErr(t, cl.Create(ctx, usersSecret))
	mustNoErr(t, cl.Create(ctx, tlsSecret))
	mustNoErr(t, cl.Create(ctx, haTLSSecret))

	groupCommit := int64(5)
	key := types.NamespacedName{Name: "ha-3", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			UsersSecretName: usersSecret.Name,
			TLSSecretName:   tlsSecret.Name,
			ObjectStore: &databasev1alpha1.TerzoObjectStoreSpec{
				URL:       "s3://terzo-dr/ha-3",
				Endpoint:  unitMinioEndpoint,
				AllowHTTP: true,
			},
			HighAvailability: &databasev1alpha1.TerzoHighAvailabilitySpec{
				Enabled:           true,
				Replicas:          3,
				SyncMode:          syncModeSync,
				MinSyncStandbys:   1,
				SynchronousCommit: "flush",
				SyncPolicy:        "strict",
				GroupCommitMs:     &groupCommit,
				TLSSecretName:     haTLSSecret.Name,
				AntiAffinity:      "soft",
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	return key, haTLSSecret
}

func assertUnitHA3Resources(t *testing.T, ctx context.Context, cl client.Client, key types.NamespacedName) {
	t.Helper()
	instance := &databasev1alpha1.Terzo{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}

	headless := &corev1.Service{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: headlessServiceName(instance), Namespace: unitNamespace}, headless))
	if !headless.Spec.PublishNotReadyAddresses || len(headless.Spec.Ports) != 3 {
		t.Fatalf("unexpected HA headless Service: publishNotReady=%t ports=%d", headless.Spec.PublishNotReadyAddresses, len(headless.Spec.Ports))
	}

	clientSvc := &corev1.Service{}
	mustNoErr(t, cl.Get(ctx, key, clientSvc))
	if clientSvc.Spec.Selector[roleLabelKey] != rolePrimaryValue || clientSvc.Spec.Selector[componentLabelKey] != componentData {
		t.Fatalf("expected client Service to select data+primary, got %v", clientSvc.Spec.Selector)
	}

	roSvc := &corev1.Service{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: readReplicaName(instance), Namespace: unitNamespace}, roSvc))
	if roSvc.Spec.Selector[roleLabelKey] != roleStandbyValue || roSvc.Spec.Selector[componentLabelKey] != componentData {
		t.Fatalf("expected -ro Service to select data+standby, got %v", roSvc.Spec.Selector)
	}

	pdb := &policyv1.PodDisruptionBudget{}
	mustNoErr(t, cl.Get(ctx, key, pdb))
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntVal != 2 {
		t.Fatalf("expected PDB minAvailable=2 for 3-pod HA cluster, got %v", pdb.Spec.MinAvailable)
	}

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 3 ||
		sts.Spec.PodManagementPolicy != appsv1.ParallelPodManagement ||
		sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType ||
		sts.Spec.Template.Spec.Affinity == nil {
		t.Fatalf("unexpected HA StatefulSet spec: replicas=%v mgmt=%s update=%s", sts.Spec.Replicas, sts.Spec.PodManagementPolicy, sts.Spec.UpdateStrategy.Type)
	}
	container := sts.Spec.Template.Spec.Containers[0]
	if len(container.Command) != 2 || container.Command[0] != "/bin/sh" ||
		!strings.Contains(container.Args[0], "--ha-tls-ca /etc/terzo/ha-tls/ca.crt") ||
		!strings.Contains(container.Args[0], "--object-store s3://terzo-dr/ha-3") ||
		findVolumeMount(container.VolumeMounts, haTLSVolumeName) == nil {
		t.Fatalf("unexpected HA container spec: cmd=%v args=%v", container.Command, container.Args)
	}
	if container.ReadinessProbe.HTTPGet.Path != "/readyz" || container.LivenessProbe.HTTPGet.Path != "/healthz" {
		t.Fatalf("unexpected HA HTTP probes: ready=%v live=%v", container.ReadinessProbe, container.LivenessProbe)
	}
	var peersEnv string
	for _, e := range container.Env {
		if e.Name == "TERZO_HA_PEERS" {
			peersEnv = e.Value
		}
	}
	if !strings.Contains(peersEnv, "1=ha-3-0.ha-3-headless.default.svc.cluster.local:50052|data|100|") ||
		!strings.Contains(peersEnv, "3=ha-3-2.ha-3-headless.default.svc.cluster.local:50052|data|100|") {
		t.Fatalf("unexpected TERZO_HA_PEERS: %s", peersEnv)
	}
}

func assertUnitHAWatchMappers(
	t *testing.T,
	ctx context.Context,
	reconciler *TerzoReconciler,
	key types.NamespacedName,
	dataPod *corev1.Pod,
	haTLSSecret *corev1.Secret,
) {
	t.Helper()
	if reqs := reconciler.requestsForPod(ctx, dataPod); len(reqs) != 1 || reqs[0].NamespacedName != key {
		t.Fatalf("unexpected requestsForPod for HA data pod: %v", reqs)
	}
	if reqs := reconciler.requestsForPod(ctx, &corev1.Service{}); reqs != nil {
		t.Fatalf("expected nil requestsForPod for non-Pod, got %v", reqs)
	}
	if reqs := reconciler.requestsForSecret(ctx, haTLSSecret); len(reqs) != 1 || reqs[0].NamespacedName != key {
		t.Fatalf("expected requestsForSecret to match ha.tlsSecretName, got %v", reqs)
	}
}

func assertUnitHA3ReadyAndFailover(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
	reconciler *TerzoReconciler,
	recorder *events.FakeRecorder,
	prober *fakeHARoleProber,
	key types.NamespacedName,
) {
	t.Helper()
	instance := &databasev1alpha1.Terzo{}
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady ||
		instance.Status.PrimaryPod != unitHA3Pod0 ||
		instance.Status.Epoch != 1 ||
		len(instance.Status.StandbyPods) != 2 ||
		instance.Status.ReadEndpoint != "grpc+tls://ha-3-ro.default.svc:50051" ||
		instance.Status.ReadyReadReplicas != 2 {
		t.Fatalf("unexpected ready HA status: %+v", instance.Status)
	}
	assertPodRoleLabel(t, ctx, cl, unitHA3Pod0, rolePrimaryValue)
	assertPodRoleLabel(t, ctx, cl, unitHA3Pod1, roleStandbyValue)
	assertPodRoleLabel(t, ctx, cl, unitHA3Pod2, roleStandbyValue)

	// Failover: ha-3-0 fails probe, ha-3-1 promoted at epoch 2.
	_ = drainEvents(recorder)
	prober.probeErrs["10.0.0.10"] = errors.New("connection refused")
	prober.probes["10.0.0.11"] = &HARoleProbe{NodeID: 2, Role: rolePrimaryValue, Epoch: 2, Ready: true}
	prober.probes["10.0.0.12"] = &HARoleProbe{NodeID: 3, Role: roleStandbyValue, Epoch: 2, Ready: true}

	mustReconcile(t, reconciler, key, requeueHAPollDelay)
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.PrimaryPod != unitHA3Pod1 || instance.Status.Epoch != 2 {
		t.Fatalf("expected failover PrimaryPod=%s Epoch=2, got primary=%q epoch=%d", unitHA3Pod1, instance.Status.PrimaryPod, instance.Status.Epoch)
	}
	assertPodRoleLabel(t, ctx, cl, unitHA3Pod0, "")
	assertPodRoleLabel(t, ctx, cl, unitHA3Pod1, rolePrimaryValue)
	assertPodRoleLabel(t, ctx, cl, unitHA3Pod2, roleStandbyValue)
	if got := countEventsContaining(drainEvents(recorder), reasonHAPrimaryElected); got != 1 {
		t.Fatalf("expected 1 HAPrimaryElected event on failover, got %d", got)
	}
}

func assertUnitHA3ZeroDowntimeUpgrade(
	t *testing.T,
	ctx context.Context,
	cl client.Client,
	reconciler *TerzoReconciler,
	recorder *events.FakeRecorder,
	prober *fakeHARoleProber,
	key types.NamespacedName,
) {
	t.Helper()
	delete(prober.probeErrs, "10.0.0.10")
	prober.probes["10.0.0.10"] = &HARoleProbe{NodeID: 1, Role: roleStandbyValue, Epoch: 2, Ready: true}
	mustReconcile(t, reconciler, key, requeueHAPollDelay)

	const imageV2 = "ghcr.io/fischerjulian/terzo:v2"
	instance := &databasev1alpha1.Terzo{}
	mustNoErr(t, cl.Get(ctx, key, instance))
	instance.Spec.Image = imageV2
	mustNoErr(t, cl.Update(ctx, instance))

	// Fake client does not auto-increment StatefulSet.Generation on SSA Apply;
	// simulate the StatefulSet controller publishing UpdateRevision=rev-2 with 0 updated pods.
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 3
	sts.Status.ReadyReplicas = 3
	sts.Status.UpdatedReplicas = 0
	sts.Status.CurrentRevision = unitRev1
	sts.Status.UpdateRevision = unitRev2
	mustNoErr(t, cl.Status().Update(ctx, sts))

	// Step A: Delete first outdated Standby (ha-3-0), NOT Primary (ha-3-1).
	mustReconcile(t, reconciler, key, requeueHAUpgradeDelay)
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseProgressing || instance.Status.EffectiveImage != unitTerzoImage {
		t.Fatalf("expected Progressing with old EffectiveImage, got phase=%s img=%s", instance.Status.Phase, instance.Status.EffectiveImage)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: unitHA3Pod0, Namespace: unitNamespace}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected outdated standby %s deleted first, got err=%v", unitHA3Pod0, err)
	}
	mustNoErr(t, cl.Create(ctx, makeHADataPod(key.Name, unitHA3Pod0, "10.0.0.10", unitRev2, true)))
	mustNoErr(t, cl.Get(ctx, key, sts))
	sts.Status.UpdatedReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))

	// Step B: Delete second outdated Standby (ha-3-2).
	mustReconcile(t, reconciler, key, requeueHAUpgradeDelay)
	if err := cl.Get(ctx, types.NamespacedName{Name: unitHA3Pod2, Namespace: unitNamespace}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected outdated standby %s deleted second, got err=%v", unitHA3Pod2, err)
	}
	mustNoErr(t, cl.Create(ctx, makeHADataPod(key.Name, unitHA3Pod2, "10.0.0.12", unitRev2, true)))
	mustNoErr(t, cl.Get(ctx, key, sts))
	sts.Status.UpdatedReplicas = 2
	mustNoErr(t, cl.Status().Update(ctx, sts))

	// Step C: Deferred switchover error keeps Primary alive; succeeding switchover emits HASwitchover.
	prober.switchoverErr = errors.New("standby catching up")
	mustReconcile(t, reconciler, key, requeueHAUpgradeDelay)
	if len(prober.switchovers) != 1 || prober.switchovers[0].podIP != "10.0.0.11" || prober.switchovers[0].targetNodeID != 1 {
		t.Fatalf("expected switchover targeting node 1 on %s, got %+v", unitHA3Pod1, prober.switchovers)
	}
	_ = drainEvents(recorder)
	prober.switchoverErr = nil
	mustReconcile(t, reconciler, key, requeueHAUpgradeDelay)
	if got := countEventsContaining(drainEvents(recorder), reasonHASwitchover); got != 1 {
		t.Fatalf("expected 1 HASwitchover event, got %d", got)
	}

	// Step D: Raft completes switchover -> demoted old Primary (ha-3-1) is recreated -> Ready on v2.
	prober.probes["10.0.0.10"] = &HARoleProbe{NodeID: 1, Role: rolePrimaryValue, Epoch: 3, Ready: true}
	prober.probes["10.0.0.11"] = &HARoleProbe{NodeID: 2, Role: roleStandbyValue, Epoch: 3, Ready: true}
	prober.probes["10.0.0.12"] = &HARoleProbe{NodeID: 3, Role: roleStandbyValue, Epoch: 3, Ready: true}
	mustReconcile(t, reconciler, key, requeueHAUpgradeDelay)
	if err := cl.Get(ctx, types.NamespacedName{Name: unitHA3Pod1, Namespace: unitNamespace}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected demoted old primary %s deleted, got err=%v", unitHA3Pod1, err)
	}
	mustNoErr(t, cl.Create(ctx, makeHADataPod(key.Name, unitHA3Pod1, "10.0.0.11", unitRev2, true)))
	mustNoErr(t, cl.Get(ctx, key, sts))
	sts.Status.UpdatedReplicas = 3
	// Under real Kubernetes UpdateStrategy=OnDelete, CurrentRevision remains at
	// unitRev1 while UpdateRevision is unitRev2 and UpdatedReplicas reaches 3.
	mustNoErr(t, cl.Status().Update(ctx, sts))

	mustReconcile(t, reconciler, key, requeueHAPollDelay)
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady ||
		instance.Status.EffectiveImage != imageV2 ||
		instance.Status.PrimaryPod != unitHA3Pod0 ||
		instance.Status.Epoch != 3 {
		t.Fatalf("expected converged v2 HA cluster, got %+v", instance.Status)
	}
}

func testUnitHA2DataPlusWitnessSuspendAndValidation(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	prober := newFakeHARoleProber()
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		HAProber: prober,
	}

	badCases := []struct {
		name string
		spec *databasev1alpha1.TerzoHighAvailabilitySpec
		want string
	}{
		{
			name: "ha-bad-one",
			spec: &databasev1alpha1.TerzoHighAvailabilitySpec{Enabled: true, Replicas: 1},
			want: "at least 2",
		},
		{
			name: "ha-bad-even",
			spec: &databasev1alpha1.TerzoHighAvailabilitySpec{Enabled: true, Replicas: 2},
			want: "odd number of Raft voters",
		},
		{
			name: "ha-bad-sync",
			spec: &databasev1alpha1.TerzoHighAvailabilitySpec{Enabled: true, Replicas: 3, SyncMode: syncModeSync, MinSyncStandbys: 3},
			want: "minSyncStandbys",
		},
	}
	for _, tc := range badCases {
		badKey := types.NamespacedName{Name: tc.name, Namespace: unitNamespace}
		bad := &databasev1alpha1.Terzo{
			ObjectMeta: metav1.ObjectMeta{Name: badKey.Name, Namespace: badKey.Namespace, Generation: 1},
			Spec:       databasev1alpha1.TerzoSpec{Image: unitTerzoImage, HighAvailability: tc.spec},
		}
		mustNoErr(t, cl.Create(ctx, bad))
		mustReconcile(t, reconciler, badKey, requeuePrerequisiteDelay)
		mustNoErr(t, cl.Get(ctx, badKey, bad))
		deg := apimeta.FindStatusCondition(bad.Status.Conditions, databasev1alpha1.ConditionDegraded)
		if bad.Status.Phase != databasev1alpha1.TerzoPhaseDegraded || deg == nil || !strings.Contains(deg.Message, tc.want) {
			t.Fatalf("%s: expected Degraded containing %q, got phase=%s cond=%v", tc.name, tc.want, bad.Status.Phase, deg)
		}
	}

	key := types.NamespacedName{Name: "ha-wit", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			HighAvailability: &databasev1alpha1.TerzoHighAvailabilitySpec{
				Enabled:               true,
				Replicas:              2,
				Witness:               &databasev1alpha1.TerzoWitnessSpec{Enabled: true},
				SyncMode:              syncModeSync,
				SyncPolicy:            "best-effort",
				DegradeToAsyncAfterMs: 15000,
				HAPort:                50062,
				ProbePort:             9095,
				TLSSecretName:         "wit-ha-tls",
				AntiAffinity:          "hard",
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)

	witTLS := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wit-ha-tls", Namespace: unitNamespace, UID: "uid-wit-tls"},
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("c"), corev1.TLSPrivateKeyKey: []byte("k")},
	}
	mustNoErr(t, cl.Create(ctx, witTLS))
	mustReconcile(t, reconciler, key, requeuePrerequisiteDelay)

	witTLS.Data[haCACertKey] = []byte("ca")
	mustNoErr(t, cl.Update(ctx, witTLS))
	mustReconcile(t, reconciler, key, requeueHAPollDelay)

	pdb := &policyv1.PodDisruptionBudget{}
	mustNoErr(t, cl.Get(ctx, key, pdb))
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntVal != 1 {
		t.Fatalf("expected PDB minAvailable=1 for 2 Data + 1 Witness, got %v", pdb.Spec.MinAvailable)
	}

	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Template.Spec.Affinity == nil ||
		len(sts.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("expected hard RequiredDuringScheduling PodAntiAffinity")
	}

	witSts := &appsv1.StatefulSet{}
	witKey := types.NamespacedName{Name: witnessStatefulSetName(instance), Namespace: unitNamespace}
	mustNoErr(t, cl.Get(ctx, witKey, witSts))
	if witSts.Spec.Replicas == nil || *witSts.Spec.Replicas != 1 {
		t.Fatalf("expected witness StatefulSet replicas=1, got %v", witSts.Spec.Replicas)
	}
	if witSts.Spec.Template.Spec.Affinity == nil ||
		len(witSts.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("expected hard PodAntiAffinity on witness StatefulSet to keep witness off data nodes")
	}
	witArgs := strings.Join(witSts.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(witArgs, "--ha-role witness --node-id 3") ||
		!strings.Contains(witArgs, "--ha-tls-ca /etc/terzo/ha-tls/ca.crt") ||
		!strings.Contains(witArgs, "3=ha-wit-witness-0.ha-wit-headless.default.svc.cluster.local:50062|witness|0") {
		t.Fatalf("unexpected witness args: %s", witArgs)
	}

	witPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ha-wit-witness-0",
			Namespace: unitNamespace,
			Labels:    map[string]string{labelTerzoInstance: key.Name, componentLabelKey: componentWitness},
		},
	}
	if reqs := reconciler.requestsForPod(ctx, witPod); reqs != nil {
		t.Fatalf("expected nil requestsForPod for witness pod, got %v", reqs)
	}

	mustNoErr(t, cl.Create(ctx, makeHADataPod(key.Name, "ha-wit-0", "10.0.1.10", unitRev1, true)))
	mustNoErr(t, cl.Create(ctx, makeHADataPod(key.Name, "ha-wit-1", "10.0.1.11", unitRev1, false)))
	prober.probes["10.0.1.10"] = &HARoleProbe{NodeID: 1, Role: rolePrimaryValue, Epoch: 1, SyncDegraded: true, Ready: true}
	prober.probes["10.0.1.11"] = &HARoleProbe{NodeID: 2, Role: roleStandbyValue, Epoch: 1, Ready: false}

	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 2
	sts.Status.ReadyReplicas = 2
	sts.Status.UpdatedReplicas = 2
	mustNoErr(t, cl.Status().Update(ctx, sts))

	witSts.Status.ObservedGeneration = witSts.Generation
	witSts.Status.Replicas = 1
	witSts.Status.ReadyReplicas = 1
	witSts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, witSts))

	mustReconcile(t, reconciler, key, requeueHAPollDelay)
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady || !instance.Status.SyncDegraded {
		t.Fatalf("expected Ready with SyncDegraded=true, got phase=%s syncDegraded=%t", instance.Status.Phase, instance.Status.SyncDegraded)
	}

	instance.Spec.HighAvailability.AntiAffinity = "none"
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueHAPollDelay)
	mustNoErr(t, cl.Get(ctx, key, sts))
	if sts.Spec.Template.Spec.Affinity != nil {
		t.Fatalf("expected nil Affinity when antiAffinity=none, got %+v", sts.Spec.Template.Spec.Affinity)
	}

	mustNoErr(t, cl.Get(ctx, key, instance))
	instance.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	mustNoErr(t, cl.Get(ctx, key, sts))
	mustNoErr(t, cl.Get(ctx, witKey, witSts))
	if *sts.Spec.Replicas != 0 || *witSts.Spec.Replicas != 0 {
		t.Fatalf("expected both Data and Witness replicas=0 when suspended, got data=%d witness=%d", *sts.Spec.Replicas, *witSts.Spec.Replicas)
	}
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 0
	sts.Status.ReadyReplicas = 0
	mustNoErr(t, cl.Status().Update(ctx, sts))
	witSts.Status.ObservedGeneration = witSts.Generation
	witSts.Status.Replicas = 0
	witSts.Status.ReadyReplicas = 0
	mustNoErr(t, cl.Status().Update(ctx, witSts))

	mustReconcile(t, reconciler, key, 0)
	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseSuspended {
		t.Fatalf("expected Phase=Suspended once both Data & Witness reach 0, got %s", instance.Status.Phase)
	}
}

func assertPodRoleLabel(t *testing.T, ctx context.Context, cl client.Client, podName, wantRole string) {
	t.Helper()
	pod := &corev1.Pod{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: podName, Namespace: unitNamespace}, pod))
	if got := pod.Labels[roleLabelKey]; got != wantRole {
		t.Fatalf("pod %s label %s = %q, want %q", podName, roleLabelKey, got, wantRole)
	}
}

func testUnitTerzoElasticWorkers(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	recorder := events.NewFakeRecorder(50)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
	}

	usersSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wk-users", Namespace: unitNamespace, UID: "uid-wk-users"},
		Data:       map[string][]byte{usersSecretKey: []byte("admin:hash")},
	}
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wk-tls", Namespace: unitNamespace, UID: "uid-wk-tls"},
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")},
	}
	mustNoErr(t, cl.Create(ctx, usersSecret))
	mustNoErr(t, cl.Create(ctx, tlsSecret))

	key := types.NamespacedName{Name: "elastic-wk", Namespace: unitNamespace}
	instance := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image:           unitTerzoImage,
			UsersSecretName: usersSecret.Name,
			TLSSecretName:   tlsSecret.Name,
			ObjectStore: &databasev1alpha1.TerzoObjectStoreSpec{
				URL:       "s3://terzo-data/wk",
				Endpoint:  unitMinioEndpoint,
				AllowHTTP: true,
			},
			Workers: &databasev1alpha1.TerzoWorkersSpec{
				Replicas: 3,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)

	// Verify headless discovery Service for workers (PublishNotReadyAddresses=false so DNS returns only Ready pods).
	wkSvc := &corev1.Service{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: workersHeadlessServiceName(instance), Namespace: unitNamespace}, wkSvc))
	if wkSvc.Spec.ClusterIP != corev1.ClusterIPNone || wkSvc.Spec.PublishNotReadyAddresses {
		t.Fatalf("unexpected workers headless Service: clusterIP=%s publishNotReady=%t", wkSvc.Spec.ClusterIP, wkSvc.Spec.PublishNotReadyAddresses)
	}

	// Verify worker Deployment (`--role worker`, replicas=3, TLS+users mounts, custom resources).
	wkDepKey := types.NamespacedName{Name: workersDeploymentName(instance), Namespace: unitNamespace}
	wkDep := &appsv1.Deployment{}
	mustNoErr(t, cl.Get(ctx, wkDepKey, wkDep))
	if wkDep.Spec.Replicas == nil || *wkDep.Spec.Replicas != 3 {
		t.Fatalf("expected workers Deployment replicas=3, got %v", wkDep.Spec.Replicas)
	}
	wkContainer := wkDep.Spec.Template.Spec.Containers[0]
	wkArgs := strings.Join(wkContainer.Args, " ")
	if !strings.Contains(wkArgs, "--role worker") || !strings.Contains(wkArgs, "--tls-cert /etc/terzo/tls/tls.crt") {
		t.Fatalf("unexpected worker args: %s", wkArgs)
	}
	if wkContainer.Resources.Requests.Cpu().String() != "500m" {
		t.Fatalf("expected custom worker CPU request 500m, got %s", wkContainer.Resources.Requests.Cpu().String())
	}

	// Verify primary StatefulSet automatically receives `--workers-dns` and worker TLS flags.
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, key, sts))
	primaryArgs := strings.Join(sts.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(primaryArgs, "--workers-dns elastic-wk-workers-headless.default.svc.cluster.local:50051") ||
		!strings.Contains(primaryArgs, "--worker-tls-ca /etc/terzo/tls/tls.crt") {
		t.Fatalf("expected --workers-dns and worker TLS flags on primary StatefulSet, got %s", primaryArgs)
	}

	// Simulate StatefulSet + Workers ready -> status.readyWorkers == 3.
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.CurrentReplicas = 1
	mustNoErr(t, cl.Status().Update(ctx, sts))
	wkDep.Status.ReadyReplicas = 3
	mustNoErr(t, cl.Status().Update(ctx, wkDep))
	mustReconcile(t, reconciler, key, 0)

	mustNoErr(t, cl.Get(ctx, key, instance))
	if instance.Status.Phase != databasev1alpha1.TerzoPhaseReady || instance.Status.ReadyWorkers != 3 {
		t.Fatalf("expected Phase=Ready and ReadyWorkers=3, got phase=%s workers=%d", instance.Status.Phase, instance.Status.ReadyWorkers)
	}

	// Default worker resources fallback when Workers.Resources is omitted + Suspend scales workers to 0.
	instance.Spec.Workers.Resources = corev1.ResourceRequirements{}
	instance.Spec.Suspended = true
	mustNoErr(t, cl.Update(ctx, instance))
	mustReconcile(t, reconciler, key, requeueWorkloadDelay)
	mustNoErr(t, cl.Get(ctx, wkDepKey, wkDep))
	if wkDep.Spec.Replicas == nil || *wkDep.Spec.Replicas != 0 {
		t.Fatalf("expected workers scaled to 0 when suspended, got %v", wkDep.Spec.Replicas)
	}
}
