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

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

func testUnitTerzoStreamingFlagsAndValidation(t *testing.T) {
	ctx := context.Background()
	cl, scheme := newUnitTestClient(t)
	reconciler := &TerzoReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(50),
	}

	// 1. Standalone Terzo with spec.streaming passes exact CLI flags.
	maxMB := int32(512)
	standalone := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: "stream-standalone", Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			Streaming: &databasev1alpha1.TerzoStreamingSpec{
				Tier0MaxMB:      &maxMB,
				CompactInterval: "2s",
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, standalone))
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: standalone.Name, Namespace: standalone.Namespace}}); err != nil {
		t.Fatalf("reconcile standalone streaming failed: %v", err)
	}
	sts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: standalone.Name, Namespace: standalone.Namespace}, sts))
	joined := strings.Join(sts.Spec.Template.Spec.Containers[0].Args, " ")
	for _, want := range []string{"--stream-tier0-max-mb 512", "--stream-compact-interval 2s"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("standalone args missing %q: %s", want, joined)
		}
	}

	// 2. HA Terzo with spec.streaming passes exact flags into HA Data pod wrapper + preserves --ha-http /metrics port.
	haMaxMB := int32(1024)
	haInst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: "stream-ha", Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			HighAvailability: &databasev1alpha1.TerzoHighAvailabilitySpec{
				Enabled:  true,
				Replicas: 3,
			},
			Streaming: &databasev1alpha1.TerzoStreamingSpec{
				Tier0MaxMB:      &haMaxMB,
				CompactInterval: "500ms",
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, haInst))
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: haInst.Name, Namespace: haInst.Namespace}}); err != nil {
		t.Fatalf("reconcile HA streaming failed: %v", err)
	}
	haSts := &appsv1.StatefulSet{}
	mustNoErr(t, cl.Get(ctx, types.NamespacedName{Name: haInst.Name, Namespace: haInst.Namespace}, haSts))
	haJoined := strings.Join(haSts.Spec.Template.Spec.Containers[0].Args, " ")
	for _, want := range []string{
		"--ha-http 0.0.0.0:9090",
		"--stream-tier0-max-mb 1024",
		"--stream-compact-interval 500ms",
	} {
		if !strings.Contains(haJoined, want) {
			t.Fatalf("HA args missing %q: %s", want, haJoined)
		}
	}

	// 3. Invalid spec.streaming values are rejected cleanly before rendering shell args.
	neg := int32(-1)
	if msg := validateStreamingSpec(&databasev1alpha1.Terzo{
		Spec: databasev1alpha1.TerzoSpec{Streaming: &databasev1alpha1.TerzoStreamingSpec{Tier0MaxMB: &neg}},
	}); !strings.Contains(msg, "tier0MaxMB") {
		t.Fatalf("expected negative tier0MaxMB error, got %q", msg)
	}
	for _, bad := range []string{"0s", "5s; rm -rf /", "abc", "-5s"} {
		if msg := validateStreamingSpec(&databasev1alpha1.Terzo{
			Spec: databasev1alpha1.TerzoSpec{Streaming: &databasev1alpha1.TerzoStreamingSpec{CompactInterval: bad}},
		}); msg == "" {
			t.Fatalf("expected validation error for compactInterval %q", bad)
		}
	}
	for _, good := range []string{"500ms", "5s", "1m", "2h", "2500"} {
		if msg := validateStreamingSpec(&databasev1alpha1.Terzo{
			Spec: databasev1alpha1.TerzoSpec{Streaming: &databasev1alpha1.TerzoStreamingSpec{CompactInterval: good}},
		}); msg != "" {
			t.Fatalf("unexpected validation error for compactInterval %q: %s", good, msg)
		}
	}

	// 4. Invalid compactInterval triggers blocked prerequisite condition during Reconcile.
	badInst := &databasev1alpha1.Terzo{
		ObjectMeta: metav1.ObjectMeta{Name: "stream-bad", Namespace: unitNamespace, Generation: 1},
		Spec: databasev1alpha1.TerzoSpec{
			Image: unitTerzoImage,
			Streaming: &databasev1alpha1.TerzoStreamingSpec{
				CompactInterval: "0ms",
			},
		},
	}
	mustNoErr(t, cl.Create(ctx, badInst))
	res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: badInst.Name, Namespace: badInst.Namespace}})
	if err != nil {
		t.Fatalf("reconcile invalid streaming returned unexpected error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected RequeueAfter > 0 when streaming spec is invalid")
	}
}
