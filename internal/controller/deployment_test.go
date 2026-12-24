package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/weidussx/ballast/internal/policy"
)

type deploymentFixture struct {
	c   client.WithWatch
	rec *events.FakeRecorder
	r   *DeploymentReconciler
}

func newDeploymentFixture(funcs *interceptor.Funcs, objs ...client.Object) *deploymentFixture {
	c := newClient(funcs, objs...)
	rec := events.NewFakeRecorder(100)
	return &deploymentFixture{c: c, rec: rec, r: &DeploymentReconciler{Client: c, Recorder: rec, Releaser: newReleaser(c, rec, t0.Add(time.Minute))}}
}

func (f *deploymentFixture) reconcile(t *testing.T, name string) reconcile.Result {
	t.Helper()
	res, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: name}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func requiredValues(p *corev1.Pod) []string {
	if p.Spec.Affinity == nil || p.Spec.Affinity.NodeAffinity == nil || p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	var out []string
	for _, term := range p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		for _, e := range term.MatchExpressions {
			out = append(out, e.Key+"="+strings.Join(e.Values, ","))
		}
	}
	return out
}

func preferredValues(p *corev1.Pod) []string {
	if p.Spec.Affinity == nil || p.Spec.Affinity.NodeAffinity == nil {
		return nil
	}
	var out []string
	for _, term := range p.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		for _, e := range term.Preference.MatchExpressions {
			out = append(out, e.Key+"="+strings.Join(e.Values, ","))
		}
	}
	return out
}

func countEvents(evs []string, prefix string) int {
	n := 0
	for _, e := range evs {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

func TestDeploymentReleasesPerPlan(t *testing.T) {
	d := deployment("web", ptr[int32](4), map[string]string{policy.AnnotationOnDemand: "50%"})
	rs1 := replicaSet(d, "web-1", "1", t0)
	rs2 := replicaSet(d, "web-2", "2", t0.Add(time.Minute))
	p1 := gatedPod(rs2, "web-2-d", t0.Add(10*time.Second))
	p2 := gatedPod(rs2, "web-2-c", t0.Add(11*time.Second))
	p2.Spec.SchedulingGates = append(p2.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "example.com/other"})
	p3 := gatedPod(rs2, "web-2-b", t0.Add(12*time.Second))
	p4 := gatedPod(rs2, "web-2-a", t0.Add(12*time.Second)) // same age as b; name wins
	old := gatedPod(rs1, "web-1-x", t0)                    // oldest Pod, but older RS
	f := newDeploymentFixture(nil, d, rs1, rs2, p1, p2, p3, p4, old)

	if res := f.reconcile(t, "web"); res.RequeueAfter != 0 {
		t.Errorf("result = %+v, want no requeue", res)
	}

	onDemand := []string{"web-2-d", "web-2-c"}
	spot := []string{"web-2-a", "web-2-b", "web-1-x"}
	for _, n := range onDemand {
		checkReleasedOnDemand(t, getPod(t, f.c, n))
	}
	for _, n := range spot {
		checkReleasedSpotPreferred(t, getPod(t, f.c, n))
	}
	if gates := getPod(t, f.c, "web-2-c").Spec.SchedulingGates; len(gates) != 1 || gates[0].Name != "example.com/other" {
		t.Errorf("other gate not kept: %+v", gates)
	}

	evs := drain(f.rec)
	if n := countEvents(evs, "Normal Released "); n != 5 {
		t.Errorf("Released events = %d, want 5: %q", n, evs)
	}
	if n := countEvents(evs, "Normal Released on-demand (floor 2 of 4 replicas"); n != 2 {
		t.Errorf("on-demand Released events = %d: %q", n, evs)
	}
	if countEvents(evs, "Warning ") != 0 {
		t.Errorf("unexpected warnings: %q", evs)
	}
	labels := map[string]string{"namespace": testNS, "deployment": "web"}
	if v, _ := metricValue("ballast_floor_target", labels); v != 2 {
		t.Errorf("floor_target = %v, want 2", v)
	}
	if v, _ := metricValue("ballast_floor_on_demand_pods", labels); v != 2 {
		t.Errorf("floor_on_demand_pods = %v, want 2", v)
	}
	if v, ok := metricValue("ballast_floor_deficit", labels); !ok || v != 0 {
		t.Errorf("floor_deficit = %v (present %v), want 0", v, ok)
	}

	// A second pass changes nothing: every Pod is released.
	checkNoopPass(t, f, "web", append(onDemand, spot...))
}

// checkReleasedOnDemand checks a Pod released onto the On-Demand floor.
func checkReleasedOnDemand(t *testing.T, p *corev1.Pod) {
	t.Helper()
	if HasGate(p) {
		t.Errorf("%s still gated", p.Name)
	}
	if p.Labels[policy.LabelCapacity] != "on-demand" {
		t.Errorf("%s label = %q, want on-demand", p.Name, p.Labels[policy.LabelCapacity])
	}
	if p.Annotations[policy.DeletionCostAnnotation] != "100" {
		t.Errorf("%s deletion cost = %q", p.Name, p.Annotations[policy.DeletionCostAnnotation])
	}
	want := []string{"karpenter.sh/capacity-type=on-demand", "eks.amazonaws.com/capacityType=ON_DEMAND"}
	if got := requiredValues(p); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%s required = %v, want %v", p.Name, got, want)
	}
}

// checkReleasedSpotPreferred checks a Pod released as others=spot-preferred.
func checkReleasedSpotPreferred(t *testing.T, p *corev1.Pod) {
	t.Helper()
	if HasGate(p) {
		t.Errorf("%s still gated", p.Name)
	}
	if p.Labels[policy.LabelCapacity] != "spot" {
		t.Errorf("%s label = %q, want spot", p.Name, p.Labels[policy.LabelCapacity])
	}
	if _, ok := p.Annotations[policy.DeletionCostAnnotation]; ok {
		t.Errorf("%s has deletion cost", p.Name)
	}
	if got := requiredValues(p); len(got) != 0 {
		t.Errorf("%s required = %v, want none (spot-preferred)", p.Name, got)
	}
	want := []string{"karpenter.sh/capacity-type=spot", "eks.amazonaws.com/capacityType=SPOT"}
	if got := preferredValues(p); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%s preferred = %v, want %v", p.Name, got, want)
	}
}

// checkNoopPass reconciles the Deployment again and checks that none of the
// named Pods is patched and no Event is emitted.
func checkNoopPass(t *testing.T, f *deploymentFixture, name string, pods []string) {
	t.Helper()
	rvs := map[string]string{}
	for _, n := range pods {
		rvs[n] = getPod(t, f.c, n).ResourceVersion
	}
	f.reconcile(t, name)
	for n, rv := range rvs {
		if getPod(t, f.c, n).ResourceVersion != rv {
			t.Errorf("%s patched on the second pass", n)
		}
	}
	if evs := drain(f.rec); len(evs) != 0 {
		t.Errorf("second pass emitted %q", evs)
	}
}

func TestDeploymentCountsReleasedOnDemandAndRollout(t *testing.T) {
	// replicas 4, floor 2. rs1 (old) still has its 2 On-Demand Pods; rs2
	// (new) has one released On-Demand Pod and two gated Pods. Only one more
	// On-Demand slot is open in rs2, so On-Demand peaks at 4 = 2x floor.
	d := deployment("web", ptr[int32](4), map[string]string{policy.AnnotationOnDemand: "2"})
	rs1 := replicaSet(d, "web-1", "1", t0)
	rs2 := replicaSet(d, "web-2", "2", t0.Add(time.Minute))
	objs := []client.Object{d, rs1, rs2,
		releasedPod(rs1, "web-1-a", t0, policy.CapacityOnDemand),
		releasedPod(rs1, "web-1-b", t0, policy.CapacityOnDemand),
		releasedPod(rs2, "web-2-a", t0.Add(time.Minute), policy.CapacityOnDemand),
		gatedPod(rs2, "web-2-b", t0.Add(2*time.Minute)),
		gatedPod(rs2, "web-2-c", t0.Add(3*time.Minute)),
	}
	f := newDeploymentFixture(nil, objs...)
	f.reconcile(t, "web")
	if got := getPod(t, f.c, "web-2-b").Labels[policy.LabelCapacity]; got != "on-demand" {
		t.Errorf("web-2-b = %q, want on-demand", got)
	}
	if got := getPod(t, f.c, "web-2-c").Labels[policy.LabelCapacity]; got != "spot" {
		t.Errorf("web-2-c = %q, want spot", got)
	}
	if v, _ := metricValue("ballast_floor_on_demand_pods", map[string]string{"namespace": testNS, "deployment": "web"}); v != 2 {
		t.Errorf("floor_on_demand_pods = %v, want 2 (newest RS only)", v)
	}
}

func TestDeploymentInactivePodsDontCount(t *testing.T) {
	d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "1"})
	rs := replicaSet(d, "web-1", "1", t0)
	failed := releasedPod(rs, "web-1-failed", t0, policy.CapacityOnDemand)
	failed.Status.Phase = corev1.PodFailed
	f := newDeploymentFixture(nil, d, rs, failed, gatedPod(rs, "web-1-new", t0.Add(time.Second)))
	f.reconcile(t, "web")
	if got := getPod(t, f.c, "web-1-new").Labels[policy.LabelCapacity]; got != "on-demand" {
		t.Errorf("replacement Pod = %q, want on-demand (failed Pod does not hold the floor)", got)
	}
}

func TestDeploymentSpotOnly(t *testing.T) {
	d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "1", policy.AnnotationOthers: "spot-only"})
	rs := replicaSet(d, "web-1", "1", t0)
	f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0), gatedPod(rs, "b", t0.Add(time.Second)))
	f.reconcile(t, "web")
	b := getPod(t, f.c, "b")
	want := []string{"karpenter.sh/capacity-type=spot", "eks.amazonaws.com/capacityType=SPOT"}
	if got := requiredValues(b); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("spot-only required = %v, want %v", got, want)
	}
	if len(preferredValues(b)) != 0 {
		t.Errorf("spot-only wrote preferred terms: %v", preferredValues(b))
	}
}

func TestDeploymentExistingRequiredAffinityUsesFallback(t *testing.T) {
	d := deployment("web", ptr[int32](1), map[string]string{policy.AnnotationOnDemand: "1"})
	rs := replicaSet(d, "web-1", "1", t0)
	p := gatedPod(rs, "a", t0)
	p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}}},
	}}}
	f := newDeploymentFixture(nil, d, rs, p)
	f.reconcile(t, "web")
	got := requiredValues(getPod(t, f.c, "a"))
	want := []string{"zone=a", "eks.amazonaws.com/capacityType=ON_DEMAND"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("required = %v, want %v", got, want)
	}
}

func assertReleasedNone(t *testing.T, c client.Client, names ...string) {
	t.Helper()
	for _, n := range names {
		p := getPod(t, c, n)
		if HasGate(p) {
			t.Errorf("%s still gated", n)
		}
		if p.Labels[policy.LabelCapacity] != "none" {
			t.Errorf("%s label = %q, want none", n, p.Labels[policy.LabelCapacity])
		}
		if p.Spec.Affinity != nil {
			t.Errorf("%s affinity = %+v, want none", n, p.Spec.Affinity)
		}
		if _, ok := p.Annotations[policy.DeletionCostAnnotation]; ok {
			t.Errorf("%s has a deletion cost", n)
		}
	}
}

func TestDeploymentOptedOutReleasesWithNoConstraint(t *testing.T) {
	d := deployment("web", ptr[int32](3), nil)
	rs := replicaSet(d, "web-1", "1", t0)
	spot := releasedPod(rs, "c", t0, policy.CapacitySpot)
	f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0), gatedPod(rs, "b", t0), spot)
	f.reconcile(t, "web")
	assertReleasedNone(t, f.c, "a", "b")
	if got := getPod(t, f.c, "c").Labels[policy.LabelCapacity]; got != "spot" {
		t.Errorf("already-released Pod relabelled to %q", got)
	}
	evs := drain(f.rec)
	if countEvents(evs, "Normal Released ") != 2 || countEvents(evs, "Warning ") != 0 {
		t.Errorf("events = %q", evs)
	}
	if _, ok := metricValue("ballast_floor_target", map[string]string{"namespace": testNS, "deployment": "web"}); ok {
		t.Error("floor gauges kept for an opted-out Deployment")
	}
}

func TestDeploymentInvalidOnDemandReleasesWithNoConstraint(t *testing.T) {
	d := deployment("web", ptr[int32](3), map[string]string{policy.AnnotationOnDemand: "lots"})
	rs := replicaSet(d, "web-1", "1", t0)
	f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0), gatedPod(rs, "b", t0))
	f.reconcile(t, "web")
	assertReleasedNone(t, f.c, "a", "b")
	evs := drain(f.rec)
	if countEvents(evs, "Warning InvalidAnnotation ") != 1 {
		t.Errorf("InvalidAnnotation events: %q", evs)
	}
	if countEvents(evs, "Normal Released ") != 2 {
		t.Errorf("Released events: %q", evs)
	}
}

func TestDeploymentInvalidOthersFallsBackToSpotPreferred(t *testing.T) {
	d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "1", policy.AnnotationOthers: "cheap"})
	rs := replicaSet(d, "web-1", "1", t0)
	f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0), gatedPod(rs, "b", t0.Add(time.Second)))
	f.reconcile(t, "web")
	if got := getPod(t, f.c, "a").Labels[policy.LabelCapacity]; got != "on-demand" {
		t.Errorf("a = %q", got)
	}
	b := getPod(t, f.c, "b")
	if len(requiredValues(b)) != 0 || len(preferredValues(b)) != 2 {
		t.Errorf("b required=%v preferred=%v; want spot-preferred", requiredValues(b), preferredValues(b))
	}
	if evs := drain(f.rec); countEvents(evs, "Warning InvalidAnnotation ") != 1 {
		t.Errorf("events = %q", evs)
	}
}

func TestDeploymentNilReplicasMeansOne(t *testing.T) {
	d := deployment("web", nil, map[string]string{policy.AnnotationOnDemand: "100%"})
	rs := replicaSet(d, "web-1", "1", t0)
	f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0), gatedPod(rs, "b", t0.Add(time.Second)))
	f.reconcile(t, "web")
	if got := getPod(t, f.c, "a").Labels[policy.LabelCapacity]; got != "on-demand" {
		t.Errorf("a = %q, want on-demand", got)
	}
	if got := getPod(t, f.c, "b").Labels[policy.LabelCapacity]; got != "spot" {
		t.Errorf("b = %q, want spot (floor is 100%% of 1)", got)
	}
}

func TestDeploymentFloorDeficit(t *testing.T) {
	d := deployment("web", ptr[int32](3), map[string]string{policy.AnnotationOnDemand: "2"})
	rs := replicaSet(d, "web-1", "1", t0)
	f := newDeploymentFixture(nil, d, rs,
		releasedPod(rs, "a", t0, policy.CapacitySpot),
		releasedPod(rs, "b", t0, policy.CapacityNone),
		gatedPod(rs, "c", t0.Add(time.Second)),
	)
	f.reconcile(t, "web")
	if got := getPod(t, f.c, "c").Labels[policy.LabelCapacity]; got != "on-demand" {
		t.Errorf("c = %q, want on-demand", got)
	}
	labels := map[string]string{"namespace": testNS, "deployment": "web"}
	if v, _ := metricValue("ballast_floor_deficit", labels); v != 1 {
		t.Errorf("floor_deficit = %v, want 1", v)
	}
	evs := drain(f.rec)
	if countEvents(evs, "Warning FloorDeficit ") != 1 {
		t.Errorf("FloorDeficit events: %q", evs)
	}
}

func TestDeploymentFewerPodsThanFloorIsNoDeficit(t *testing.T) {
	d := deployment("web", ptr[int32](3), map[string]string{policy.AnnotationOnDemand: "3"})
	rs := replicaSet(d, "web-1", "1", t0)
	f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0))
	f.reconcile(t, "web")
	if evs := drain(f.rec); countEvents(evs, "Warning FloorDeficit ") != 0 {
		t.Errorf("events = %q", evs)
	}
}

func TestDeploymentNewestByRevision(t *testing.T) {
	// rs-b has the higher revision although it is older and sorts first by
	// name; it is the newest.
	d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "1"})
	rsA := replicaSet(d, "web-a", "2", t0)
	rsB := replicaSet(d, "web-b", "10", t0.Add(-time.Hour))
	f := newDeploymentFixture(nil, d, rsA, rsB, gatedPod(rsA, "in-a", t0), gatedPod(rsB, "in-b", t0.Add(time.Hour)))
	f.reconcile(t, "web")
	if got := getPod(t, f.c, "in-b").Labels[policy.LabelCapacity]; got != "on-demand" {
		t.Errorf("Pod of revision 10 = %q, want on-demand", got)
	}
	if got := getPod(t, f.c, "in-a").Labels[policy.LabelCapacity]; got != "spot" {
		t.Errorf("Pod of revision 2 = %q, want spot", got)
	}
}

func TestNewestReplicaSet(t *testing.T) {
	d := deployment("web", nil, nil)
	cases := []struct {
		name string
		rs   []appsv1.ReplicaSet
		want string
	}{
		{"empty", nil, ""},
		{"by revision", []appsv1.ReplicaSet{*replicaSet(d, "a", "3", t0), *replicaSet(d, "b", "12", t0)}, "b"},
		{"tie by creation", []appsv1.ReplicaSet{*replicaSet(d, "a", "1", t0.Add(time.Second)), *replicaSet(d, "b", "1", t0)}, "a"},
		{"tie by name", []appsv1.ReplicaSet{*replicaSet(d, "b", "", t0), *replicaSet(d, "a", "", t0)}, "b"},
		{"malformed revision counts as 0", []appsv1.ReplicaSet{*replicaSet(d, "a", "x", t0.Add(time.Hour)), *replicaSet(d, "b", "1", t0)}, "b"},
	}
	for _, tc := range cases {
		if got := newestReplicaSet(tc.rs); got != tc.want {
			t.Errorf("%s: newest = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDeploymentIgnoresObjectsOfAnotherOwnerUID(t *testing.T) {
	// A ReplicaSet whose owner has the same name but another UID (a deleted
	// and recreated Deployment), and a Pod whose RS has the same name but
	// another UID, are not this Deployment's.
	d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "2"})
	rs := replicaSet(d, "web-1", "1", t0)
	strangerD := deployment("web", nil, nil)
	strangerD.UID = "uid-old-web"
	strangerRS := replicaSet(strangerD, "web-0", "5", t0)
	strangerPod := gatedPod(strangerRS, "stranger", t0)
	impostorRS := replicaSet(d, "web-1", "1", t0)
	impostorRS.UID = "uid-other-web-1"
	impostor := gatedPod(impostorRS, "impostor", t0)
	f := newDeploymentFixture(nil, d, rs, strangerRS, strangerPod, impostor, gatedPod(rs, "mine", t0))
	f.reconcile(t, "web")
	if got := getPod(t, f.c, "mine").Labels[policy.LabelCapacity]; got != "on-demand" {
		t.Errorf("mine = %q, want on-demand (stranger RS revision 5 must not be the newest)", got)
	}
	for _, n := range []string{"stranger", "impostor"} {
		if !HasGate(getPod(t, f.c, n)) {
			t.Errorf("%s released by the wrong Deployment", n)
		}
	}
}

func TestDeploymentNotFound(t *testing.T) {
	f := newDeploymentFixture(nil)
	// Seed a gauge, then expect it gone.
	d := deployment("gone", ptr[int32](1), map[string]string{policy.AnnotationOnDemand: "1"})
	f2 := newDeploymentFixture(nil, d)
	f2.reconcile(t, "gone")
	if _, ok := metricValue("ballast_floor_target", map[string]string{"namespace": testNS, "deployment": "gone"}); !ok {
		t.Fatal("gauge not set by the seeding reconcile")
	}
	if res := f.reconcile(t, "gone"); res != (reconcile.Result{}) {
		t.Errorf("result = %+v", res)
	}
	if _, ok := metricValue("ballast_floor_target", map[string]string{"namespace": testNS, "deployment": "gone"}); ok {
		t.Error("gauge kept for a deleted Deployment")
	}
}

func TestDeploymentConflictRequeuesAndSuppressesDeficit(t *testing.T) {
	d := deployment("web", ptr[int32](3), map[string]string{policy.AnnotationOnDemand: "2"})
	rs := replicaSet(d, "web-1", "1", t0)
	funcs := &interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if obj.GetName() == "a" {
			return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "a", errors.New("stale"))
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}
	f := newDeploymentFixture(funcs, d, rs,
		releasedPod(rs, "s", t0, policy.CapacitySpot),
		gatedPod(rs, "a", t0.Add(time.Second)),
		gatedPod(rs, "b", t0.Add(2*time.Second)),
	)
	res := f.reconcile(t, "web")
	if res.RequeueAfter != time.Second {
		t.Errorf("RequeueAfter = %s, want 1s", res.RequeueAfter)
	}
	if !HasGate(getPod(t, f.c, "a")) {
		t.Error("conflicting Pod released")
	}
	if HasGate(getPod(t, f.c, "b")) {
		t.Error("other Pods should still be released after a conflict")
	}
	if evs := drain(f.rec); countEvents(evs, "Warning FloorDeficit ") != 0 {
		t.Errorf("FloorDeficit emitted on a pass that will be retried: %q", evs)
	}
}

func TestDeploymentNotFoundOnPatchRequeues(t *testing.T) {
	d := deployment("web", ptr[int32](1), nil)
	rs := replicaSet(d, "web-1", "1", t0)
	funcs := &interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, obj.GetName())
	}}
	f := newDeploymentFixture(funcs, d, rs, gatedPod(rs, "a", t0))
	if res := f.reconcile(t, "web"); res.RequeueAfter != time.Second {
		t.Errorf("RequeueAfter = %s, want 1s", res.RequeueAfter)
	}
}

func TestDeploymentPatchErrorIsReturned(t *testing.T) {
	d := deployment("web", ptr[int32](1), map[string]string{policy.AnnotationOnDemand: "1"})
	rs := replicaSet(d, "web-1", "1", t0)
	funcs := &interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
		return errors.New("apiserver down")
	}}
	f := newDeploymentFixture(funcs, d, rs, gatedPod(rs, "a", t0))
	if _, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "web"}}); err == nil {
		t.Error("want the patch error returned")
	}
}

func TestPodToDeployment(t *testing.T) {
	d := deployment("web", nil, nil)
	rs := replicaSet(d, "web-1", "1", t0)
	bareRS := replicaSet(nil, "bare", "", t0)
	f := newDeploymentFixture(nil, d, rs, bareRS)
	ctx := context.Background()

	got := f.r.podToDeployment(ctx, gatedPod(rs, "a", t0))
	if len(got) != 1 || got[0].Name != "web" || got[0].Namespace != testNS {
		t.Errorf("podToDeployment = %+v", got)
	}
	if got := f.r.podToDeployment(ctx, gatedPod(bareRS, "b", t0)); len(got) != 0 {
		t.Errorf("bare RS mapped to %+v", got)
	}
	if got := f.r.podToDeployment(ctx, gatedPod(nil, "c", t0)); len(got) != 0 {
		t.Errorf("bare Pod mapped to %+v", got)
	}
	missing := replicaSet(d, "missing", "", t0)
	if got := f.r.podToDeployment(ctx, gatedPod(missing, "d", t0)); len(got) != 0 {
		t.Errorf("Pod of a missing RS mapped to %+v", got)
	}
}

// managedPodsOnly mimics the manager's Pod cache, which only holds Pods
// labelled policy.LabelCapacity (cmd/ballast/main.go:103-135).
func managedPodsOnly() *interceptor.Funcs {
	return &interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if err := c.List(ctx, list, opts...); err != nil {
			return err
		}
		if pl, ok := list.(*corev1.PodList); ok {
			kept := pl.Items[:0]
			for _, p := range pl.Items {
				if _, ok := p.Labels[policy.LabelCapacity]; ok {
					kept = append(kept, p)
				}
			}
			pl.Items = kept
		}
		return nil
	}}
}

// The contract's deficit is min(F, live newest-RS Pods) - D, and the
// FloorDeficit message names Pods "created before opt-in" or "while the
// webhook was down". Those Pods never got the capacity label, so with the
// label-filtered cache the reconciler never sees them and reports no
// deficit at all.
func TestDeploymentDeficitCountsUnlabelledPods(t *testing.T) {
	d := deployment("web", ptr[int32](3), map[string]string{policy.AnnotationOnDemand: "2"})
	rs := replicaSet(d, "web-1", "1", t0)
	rs.Status.Replicas = 3 // the ReplicaSet controller counts every Pod, labelled or not
	var objs []client.Object
	for _, n := range []string{"a", "b", "c"} {
		p := releasedPod(rs, n, t0, "")
		delete(p.Labels, policy.LabelCapacity) // admitted before opt-in / while failing open
		p.Status.Phase = corev1.PodRunning
		objs = append(objs, p)
	}
	f := newDeploymentFixture(managedPodsOnly(), append([]client.Object{d, rs}, objs...)...)
	f.reconcile(t, "web")
	if v, _ := metricValue("ballast_floor_deficit", map[string]string{"namespace": testNS, "deployment": "web"}); v != 2 {
		t.Errorf("floor_deficit = %v, want 2", v)
	}
	if evs := drain(f.rec); countEvents(evs, "Warning FloorDeficit ") != 1 {
		t.Errorf("events = %q, want one FloorDeficit", evs)
	}
}

func TestOptInPredicate(t *testing.T) {
	in := deployment("web", nil, map[string]string{policy.AnnotationOnDemand: "1"})
	out := deployment("web", nil, nil)
	if !optInPredicate.Create(event.CreateEvent{Object: in}) || optInPredicate.Create(event.CreateEvent{Object: out}) {
		t.Error("create")
	}
	if !optInPredicate.Delete(event.DeleteEvent{Object: in}) || optInPredicate.Delete(event.DeleteEvent{Object: out}) {
		t.Error("delete")
	}
	if !optInPredicate.Generic(event.GenericEvent{Object: in}) || optInPredicate.Generic(event.GenericEvent{Object: out}) {
		t.Error("generic")
	}
	// Opting out must still reach Reconcile so gated Pods are released.
	if !optInPredicate.Update(event.UpdateEvent{ObjectOld: in, ObjectNew: out}) {
		t.Error("update in → out filtered")
	}
	if !optInPredicate.Update(event.UpdateEvent{ObjectOld: out, ObjectNew: in}) {
		t.Error("update out → in filtered")
	}
	if optInPredicate.Update(event.UpdateEvent{ObjectOld: out, ObjectNew: out}) {
		t.Error("update out → out passed")
	}
	if hasOptIn(gatedPod(nil, "p", t0)) {
		t.Error("hasOptIn true for a Pod")
	}
}

func warningKeys(r *DeploymentReconciler) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.lastWarning)
}

// A tenant rewriting an invalid annotation in a loop must not grow the
// leader's memory: one entry per Deployment and reason, cleared on delete.
func TestWarningStateIsBoundedAndForgotten(t *testing.T) {
	d := deployment("web", ptr[int32](1), map[string]string{policy.AnnotationOnDemand: "bad-0"})
	f := newDeploymentFixture(nil, d)
	f.r.EventEvery = 10 * time.Minute
	f.r.Now = func() time.Time { return t0 }
	for i := range 50 {
		d.Spec.Template.Annotations[policy.AnnotationOnDemand] = fmt.Sprintf("bad-%d-%s", i, strings.Repeat("x", 300))
		if err := f.c.Update(context.Background(), d); err != nil {
			t.Fatal(err)
		}
		f.reconcile(t, "web")
	}
	if n := warningKeys(f.r); n != 1 {
		t.Errorf("lastWarning has %d entries, want 1", n)
	}
	// A changed note is still emitted at once (same rule as before).
	if n := countEvents(drain(f.rec), "Warning InvalidAnnotation "); n != 50 {
		t.Errorf("InvalidAnnotation events = %d, want 50", n)
	}

	if err := f.c.Delete(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t, "web")
	if n := warningKeys(f.r); n != 0 {
		t.Errorf("lastWarning has %d entries after delete, want 0", n)
	}
}

func TestWarningRateLimit(t *testing.T) {
	d := deployment("web", ptr[int32](1), map[string]string{policy.AnnotationOnDemand: "lots"})
	f := newDeploymentFixture(nil, d)
	now := t0
	f.r.EventEvery = 10 * time.Minute
	f.r.Now = func() time.Time { return now }
	f.reconcile(t, "web")
	f.reconcile(t, "web") // same note, inside EventEvery: suppressed
	now = now.Add(11 * time.Minute)
	f.reconcile(t, "web") // EventEvery passed: repeated
	if n := countEvents(drain(f.rec), "Warning InvalidAnnotation "); n != 2 {
		t.Errorf("InvalidAnnotation events = %d, want 2", n)
	}

	// Opting out clears the state, so a new mistake is reported at once.
	delete(d.Spec.Template.Annotations, policy.AnnotationOnDemand)
	if err := f.c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t, "web")
	if n := warningKeys(f.r); n != 0 {
		t.Errorf("lastWarning has %d entries after opt-out", n)
	}
	d.Spec.Template.Annotations = map[string]string{policy.AnnotationOnDemand: "lots"}
	if err := f.c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t, "web")
	if n := countEvents(drain(f.rec), "Warning InvalidAnnotation "); n != 1 {
		t.Errorf("InvalidAnnotation after re-opt-in = %d, want 1", n)
	}
}

// Event notes quote at most policy.MaxQuotedValue bytes of user input; the
// API server rejects notes over 1 KiB.
func TestEventNotesStayUnder1KiB(t *testing.T) {
	hostile := strings.Repeat("\U000f0000", 50000)
	for _, ann := range []map[string]string{
		{policy.AnnotationOnDemand: hostile},
		{policy.AnnotationOnDemand: "1", policy.AnnotationOthers: hostile},
		{policy.AnnotationOnDemand: strings.Repeat("0", 200) + "1"},
	} {
		name := strings.Repeat("n", 253) // longest Deployment and ReplicaSet names
		d := deployment(name, ptr[int32](2), ann)
		rs := replicaSet(d, strings.Repeat("r", 253), "1", t0)
		f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0), gatedPod(rs, "b", t0.Add(time.Second)))
		f.reconcile(t, name)
		evs := drain(f.rec)
		if len(evs) == 0 {
			t.Fatal("no events")
		}
		for _, e := range evs {
			if len(e) > 1024 {
				t.Errorf("event is %d bytes: %.150q", len(e), e)
			}
		}
	}
}

func TestDeploymentReleasesInBatches(t *testing.T) {
	d := deployment("web", ptr[int32](5), map[string]string{policy.AnnotationOnDemand: "2"})
	rs := replicaSet(d, "web-1", "1", t0)
	objs := []client.Object{d, rs}
	for i := range 5 {
		objs = append(objs, gatedPod(rs, fmt.Sprintf("p%d", i), t0.Add(time.Duration(i)*time.Second)))
	}
	f := newDeploymentFixture(nil, objs...)
	f.r.MaxReleasesPerPass = 2

	gated := func() int {
		n := 0
		for i := range 5 {
			if HasGate(getPod(t, f.c, fmt.Sprintf("p%d", i))) {
				n++
			}
		}
		return n
	}
	for pass, want := range []int{3, 1} {
		if res := f.reconcile(t, "web"); res.RequeueAfter != nextBatch {
			t.Errorf("pass %d: RequeueAfter = %s, want %s", pass, res.RequeueAfter, nextBatch)
		}
		if got := gated(); got != want {
			t.Errorf("pass %d: %d Pods still gated, want %d", pass, got, want)
		}
	}
	if res := f.reconcile(t, "web"); res.RequeueAfter != 0 {
		t.Errorf("last pass: RequeueAfter = %s", res.RequeueAfter)
	}
	// Same decisions as one big pass: the two oldest are the floor.
	for i, want := range []string{"on-demand", "on-demand", "spot", "spot", "spot"} {
		if got := getPod(t, f.c, fmt.Sprintf("p%d", i)).Labels[policy.LabelCapacity]; got != want {
			t.Errorf("p%d = %q, want %q", i, got, want)
		}
	}
}

func TestDeploymentReleaseAllInBatches(t *testing.T) {
	d := deployment("web", ptr[int32](3), nil) // opted out
	rs := replicaSet(d, "web-1", "1", t0)
	f := newDeploymentFixture(nil, d, rs, gatedPod(rs, "a", t0), gatedPod(rs, "b", t0), gatedPod(rs, "c", t0))
	f.r.MaxReleasesPerPass = 2
	if res := f.reconcile(t, "web"); res.RequeueAfter != nextBatch {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, nextBatch)
	}
	if res := f.reconcile(t, "web"); res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %s, want none", res.RequeueAfter)
	}
	assertReleasedNone(t, f.c, "a", "b", "c")
}

// With several workers, Deployments are reconciled in parallel; the shared
// maps must hold up (run with -race).
func TestDeploymentReconcilerConcurrent(t *testing.T) {
	var objs []client.Object
	const n = 16
	for i := range n {
		name := fmt.Sprintf("web%d", i)
		ann := map[string]string{policy.AnnotationOnDemand: "2"}
		if i%2 == 1 {
			ann[policy.AnnotationOnDemand] = "bad"
		}
		d := deployment(name, ptr[int32](3), ann)
		rs := replicaSet(d, name+"-1", "1", t0)
		rs.Status.Replicas = 3
		objs = append(objs, d, rs, releasedPod(rs, name+"-s", t0, policy.CapacitySpot), gatedPod(rs, name+"-g", t0))
	}
	f := newDeploymentFixture(nil, objs...)
	f.rec = events.NewFakeRecorder(10 * n)
	f.r.Recorder, f.r.Releaser.Recorder = f.rec, f.rec
	f.r.EventEvery = time.Minute

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			for range 3 {
				if _, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: fmt.Sprintf("web%d", i)}}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if got := warningKeys(f.r); got != n {
		t.Errorf("lastWarning entries = %d, want %d (one per Deployment)", got, n)
	}
}

// Reproduces the informer cache-lag + 1-second CreationTimestamp race:
// web-aaa is released to on-demand, then web-000 (same 1s timestamp, earlier
// lexicographic name) arrives before the watch cache observes web-aaa's patch.
// The recent-release tracker must prevent double-allocating the On-Demand floor.
func TestDeploymentRecentReleasePreventsStaleCacheOverAllocation(t *testing.T) {
	d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "1"})
	rs := replicaSet(d, "web-1", "1", t0)
	webAAA := gatedPod(rs, "web-aaa", t0)
	staleSnapshot := webAAA.DeepCopy()

	staleCache := false
	patchCalls := map[string]int{}
	funcs := &interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if staleCache {
				if pl, ok := list.(*corev1.PodList); ok {
					for i := range pl.Items {
						if pl.Items[i].Name == "web-aaa" {
							pl.Items[i] = *staleSnapshot.DeepCopy()
						}
					}
				}
			}
			return nil
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patchCalls[obj.GetName()]++
			return c.Patch(ctx, obj, patch, opts...)
		},
	}

	now := t0
	f := newDeploymentFixture(funcs, d, rs, webAAA)
	f.r.Now = func() time.Time { return now }

	// Pass 1: web-aaa is released as on-demand.
	f.reconcile(t, "web")
	checkReleasedOnDemand(t, getPod(t, f.c, "web-aaa"))

	// Pass 2: web-000 is created in the same 1s bucket, while the watch cache
	// still returns the stale gated copy of web-aaa.
	if err := f.c.Create(context.Background(), gatedPod(rs, "web-000", t0)); err != nil {
		t.Fatal(err)
	}
	staleCache = true
	f.reconcile(t, "web")

	checkReleasedOnDemand(t, getPod(t, f.c, "web-aaa"))
	checkReleasedSpotPreferred(t, getPod(t, f.c, "web-000"))
	if patchCalls["web-aaa"] != 1 {
		t.Errorf("web-aaa patch count = %d, want 1 (should not re-patch a recently released Pod)", patchCalls["web-aaa"])
	}

	// Pass 3: once the cache catches up, entries for ungated Pods are deleted.
	staleCache = false
	f.reconcile(t, "web")
	f.r.mu.Lock()
	remaining := len(f.r.recentReleases)
	f.r.mu.Unlock()
	if remaining != 0 {
		t.Errorf("recentReleases has %d entries after cache caught up, want 0", remaining)
	}
}

// A non-conflict patch error on Pod #1 must not starve Pod #2 in the same
// reconcile pass, and the error must still be returned so Pod #1 is retried.
func TestDeploymentBatchReleaseContinuesAfterError(t *testing.T) {
	t.Run("opted-in releasePlan", func(t *testing.T) {
		d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "1"})
		rs := replicaSet(d, "web-1", "1", t0)
		boom := errors.New("admission policy denied pod-1")
		funcs := &interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetName() == "pod-1" {
				return boom
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}
		f := newDeploymentFixture(funcs, d, rs,
			gatedPod(rs, "pod-1", t0),
			gatedPod(rs, "pod-2", t0.Add(time.Second)),
		)
		_, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "web"}})
		if !errors.Is(err, boom) {
			t.Fatalf("Reconcile err = %v, want wrapped %v", err, boom)
		}
		if !HasGate(getPod(t, f.c, "pod-1")) {
			t.Error("pod-1 should remain gated after patch error")
		}
		checkReleasedSpotPreferred(t, getPod(t, f.c, "pod-2"))
	})

	t.Run("opted-out releaseAll", func(t *testing.T) {
		d := deployment("web-out", ptr[int32](2), nil)
		rs := replicaSet(d, "web-out-1", "1", t0)
		boom := errors.New("transient error on pod-1")
		funcs := &interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetName() == "pod-1" {
				return boom
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}
		f := newDeploymentFixture(funcs, d, rs,
			gatedPod(rs, "pod-1", t0),
			gatedPod(rs, "pod-2", t0.Add(time.Second)),
		)
		_, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "web-out"}})
		if !errors.Is(err, boom) {
			t.Fatalf("Reconcile err = %v, want wrapped %v", err, boom)
		}
		if !HasGate(getPod(t, f.c, "pod-1")) {
			t.Error("pod-1 should remain gated after patch error")
		}
		assertReleasedNone(t, f.c, "pod-2")
	})
}
