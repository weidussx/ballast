package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	"github.com/weidussx/ballast/internal/metrics"
	"github.com/weidussx/ballast/internal/policy"
)

func TestReleaseOnDemand(t *testing.T) {
	p := gatedPod(nil, "p", t0)
	p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "example.com/other"})
	c := newClient(nil, p)
	rec := events.NewFakeRecorder(10)
	r := newReleaser(c, rec, t0.Add(3*time.Second))

	cur := getPod(t, c, "p")
	if err := r.Release(context.Background(), cur, policy.DecisionFor(true, policy.OthersSpotPreferred), metrics.ReasonFloor, "on-demand (floor 2)"); err != nil {
		t.Fatal(err)
	}
	got := getPod(t, c, "p")
	if !reflect.DeepEqual(got.Spec.SchedulingGates, []corev1.PodSchedulingGate{{Name: "example.com/other"}}) {
		t.Errorf("gates = %+v; want only the other gate", got.Spec.SchedulingGates)
	}
	if got.Labels[policy.LabelCapacity] != "on-demand" || got.Labels["app"] != "web" {
		t.Errorf("labels = %v", got.Labels)
	}
	if got.Annotations[policy.DeletionCostAnnotation] != "100" {
		t.Errorf("deletion cost = %q, want 100", got.Annotations[policy.DeletionCostAnnotation])
	}
	if got.Annotations[policy.AnnotationOnDemand] != "2" {
		t.Error("existing annotation lost")
	}
	terms := got.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 2 || terms[0].MatchExpressions[0].Values[0] != "on-demand" || terms[1].MatchExpressions[0].Values[0] != "ON_DEMAND" {
		t.Errorf("required terms = %+v", terms)
	}
	// The caller's object reflects the patched state.
	if HasGate(cur) || cur.Labels[policy.LabelCapacity] != "on-demand" {
		t.Errorf("caller's Pod not updated: %+v", cur)
	}
	evs := drain(rec)
	if len(evs) != 1 || evs[0] != "Normal Released on-demand (floor 2)" {
		t.Errorf("events = %q", evs)
	}
}

func TestReleaseNoneWritesNoConstraint(t *testing.T) {
	p := gatedPod(nil, "p", t0)
	p.Labels = nil
	c := newClient(nil, p)
	rec := events.NewFakeRecorder(10)
	r := newReleaser(c, rec, t0)
	if err := r.Release(context.Background(), getPod(t, c, "p"), policy.Decision{Capacity: policy.CapacityNone}, metrics.ReasonTimeout, "timed out"); err != nil {
		t.Fatal(err)
	}
	got := getPod(t, c, "p")
	if HasGate(got) || len(got.Spec.SchedulingGates) != 0 {
		t.Errorf("gates = %+v", got.Spec.SchedulingGates)
	}
	if got.Spec.Affinity != nil {
		t.Errorf("affinity = %+v, want none", got.Spec.Affinity)
	}
	if got.Labels[policy.LabelCapacity] != "none" {
		t.Errorf("labels = %v", got.Labels)
	}
	if _, ok := got.Annotations[policy.DeletionCostAnnotation]; ok {
		t.Error("deletion cost written for capacity none")
	}
	if evs := drain(rec); len(evs) != 1 || !strings.HasPrefix(evs[0], "Warning GateTimeout ") {
		t.Errorf("events = %q, want one GateTimeout warning", evs)
	}
}

func TestReleaseZeroDeletionCostWritesNoAnnotation(t *testing.T) {
	c := newClient(nil, gatedPod(nil, "p", t0))
	r := newReleaser(c, events.NewFakeRecorder(10), t0)
	r.DeletionCost = 0
	if err := r.Release(context.Background(), getPod(t, c, "p"), policy.DecisionFor(true, ""), metrics.ReasonFloor, "x"); err != nil {
		t.Fatal(err)
	}
	if _, ok := getPod(t, c, "p").Annotations[policy.DeletionCostAnnotation]; ok {
		t.Error("deletion cost written with DeletionCost 0")
	}
}

func TestReleaseUngatedIsNoop(t *testing.T) {
	p := releasedPod(nil, "p", t0, policy.CapacitySpot)
	c := newClient(nil, p)
	rec := events.NewFakeRecorder(10)
	r := newReleaser(c, rec, t0)
	before := getPod(t, c, "p")
	if err := r.Release(context.Background(), before.DeepCopy(), policy.DecisionFor(true, ""), metrics.ReasonFloor, "x"); err != nil {
		t.Fatal(err)
	}
	if after := getPod(t, c, "p"); after.ResourceVersion != before.ResourceVersion {
		t.Error("ungated Pod was patched")
	}
	if evs := drain(rec); len(evs) != 0 {
		t.Errorf("events = %q", evs)
	}
}

func TestReleaseStaleResourceVersionConflicts(t *testing.T) {
	c := newClient(nil, gatedPod(nil, "p", t0))
	r := newReleaser(c, events.NewFakeRecorder(10), t0)
	stale := getPod(t, c, "p")
	// Someone else changes the Pod after we read it.
	fresh := stale.DeepCopy()
	fresh.Labels["other"] = "x"
	if err := c.Update(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	err := r.Release(context.Background(), stale, policy.DecisionFor(true, ""), metrics.ReasonFloor, "x")
	if !apierrors.IsConflict(err) {
		t.Fatalf("Release with stale resourceVersion = %v, want Conflict", err)
	}
	if !HasGate(getPod(t, c, "p")) {
		t.Error("gate removed despite the conflict")
	}
}

func TestActive(t *testing.T) {
	now := metav1.Now()
	cases := []struct {
		name string
		pod  corev1.Pod
		want bool
	}{
		{"pending", corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}, true},
		{"running", corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}, true},
		{"succeeded", corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodSucceeded}}, false},
		{"failed", corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed}}, false},
		{"terminating", corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now}}, false},
	}
	for _, tc := range cases {
		if got := active(&tc.pod); got != tc.want {
			t.Errorf("%s: active = %v, want %v", tc.name, got, tc.want)
		}
	}
}
