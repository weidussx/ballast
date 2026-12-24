package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/weidussx/ballast/internal/policy"
)

type gateFixture struct {
	c   client.WithWatch
	rec *events.FakeRecorder
	now time.Time
	r   *GateReconciler
}

func newGateFixture(funcs *interceptor.Funcs, objs ...client.Object) *gateFixture {
	c := newClient(funcs, objs...)
	rec := events.NewFakeRecorder(100)
	f := &gateFixture{c: c, rec: rec, now: t0}
	clock := func() time.Time { return f.now }
	rel := newReleaser(c, rec, t0)
	rel.Now = clock
	f.r = &GateReconciler{Client: c, Recorder: rec, Releaser: rel, WarnAfter: 60 * time.Second, Timeout: 120 * time.Second, Now: clock}
	return f
}

func (f *gateFixture) reconcileAt(t *testing.T, name string, age time.Duration) reconcile.Result {
	t.Helper()
	f.now = t0.Add(age)
	res, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: name}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

// deploymentPod returns a Deployment → ReplicaSet → gated Pod chain; the
// Pod is created at t0.
func deploymentPod() []client.Object {
	d := deployment("web", ptr[int32](2), map[string]string{policy.AnnotationOnDemand: "1"})
	rs := replicaSet(d, "web-1", "1", t0)
	return []client.Object{d, rs, gatedPod(rs, "p", t0)}
}

func slowCount() float64 {
	v, _ := metricValue("ballast_gate_slow_total", map[string]string{"namespace": testNS})
	return v
}

func TestGateRequeuesUntilWarn(t *testing.T) {
	f := newGateFixture(nil, deploymentPod()...)
	if res := f.reconcileAt(t, "p", 0); res.RequeueAfter != 60*time.Second {
		t.Errorf("at 0s RequeueAfter = %s, want 60s", res.RequeueAfter)
	}
	if res := f.reconcileAt(t, "p", 25*time.Second); res.RequeueAfter != 35*time.Second {
		t.Errorf("at 25s RequeueAfter = %s, want 35s", res.RequeueAfter)
	}
	if evs := drain(f.rec); len(evs) != 0 {
		t.Errorf("events before WarnAfter: %q", evs)
	}
	if !HasGate(getPod(t, f.c, "p")) {
		t.Error("Pod released before the timeout")
	}
}

func TestGateWarnsOnce(t *testing.T) {
	f := newGateFixture(nil, deploymentPod()...)
	before := slowCount()
	if res := f.reconcileAt(t, "p", 70*time.Second); res.RequeueAfter != 50*time.Second {
		t.Errorf("at 70s RequeueAfter = %s, want 50s", res.RequeueAfter)
	}
	if res := f.reconcileAt(t, "p", 80*time.Second); res.RequeueAfter != 40*time.Second {
		t.Errorf("at 80s RequeueAfter = %s, want 40s", res.RequeueAfter)
	}
	evs := drain(f.rec)
	if len(evs) != 1 || !strings.HasPrefix(evs[0], "Warning GateSlow gated for 1m10s") {
		t.Errorf("events = %q, want one GateSlow", evs)
	}
	if got := slowCount() - before; got != 1 {
		t.Errorf("gate_slow_total grew by %v, want 1", got)
	}
	if !HasGate(getPod(t, f.c, "p")) {
		t.Error("Pod released at the warning")
	}
}

func TestGateTimeoutReleases(t *testing.T) {
	f := newGateFixture(nil, deploymentPod()...)
	f.reconcileAt(t, "p", 61*time.Second) // warn first
	drain(f.rec)
	if res := f.reconcileAt(t, "p", 120*time.Second); res != (reconcile.Result{}) {
		t.Errorf("result = %+v, want done", res)
	}
	assertReleasedNone(t, f.c, "p")
	evs := drain(f.rec)
	if len(evs) != 1 || !strings.HasPrefix(evs[0], "Warning GateTimeout still gated after 2m0s (limit 2m0s)") {
		t.Errorf("events = %q, want one GateTimeout", evs)
	}
	if _, ok := f.r.warned.Load(types.NamespacedName{Namespace: testNS, Name: "p"}); ok {
		t.Error("warned entry kept after release")
	}
	// Reconciling the released Pod is a no-op.
	if res := f.reconcileAt(t, "p", 200*time.Second); res != (reconcile.Result{}) {
		t.Errorf("result after release = %+v", res)
	}
	if evs := drain(f.rec); len(evs) != 0 {
		t.Errorf("events after release: %q", evs)
	}
}

func TestGateTimeoutBeforeOwnerCheck(t *testing.T) {
	// A bare Pod past the timeout is released as a timeout, not as an
	// unsupported owner.
	f := newGateFixture(nil, gatedPod(nil, "bare", t0))
	f.reconcileAt(t, "bare", 3*time.Minute)
	assertReleasedNone(t, f.c, "bare")
	if evs := drain(f.rec); len(evs) != 1 || !strings.HasPrefix(evs[0], "Warning GateTimeout ") {
		t.Errorf("events = %q", evs)
	}
}

func TestGateUnsupportedOwner(t *testing.T) {
	sts := gatedPod(nil, "x", t0)
	sts.OwnerReferences = []metav1.OwnerReference{controllerRef("apps/v1", "StatefulSet", "sts", "uid-sts")}
	bareRS := replicaSet(nil, "bare-rs", "", t0)
	d := deployment("gone", nil, nil)
	orphanRS := replicaSet(d, "orphan-rs", "1", t0) // its Deployment is not in the client

	// Same-name ReplicaSet / Deployment with a different UID (deleted and recreated).
	liveD := deployment("recreated", nil, nil)
	liveRS := replicaSet(liveD, "recreated-rs", "1", t0)
	staleRefPod := gatedPod(liveRS, "x", t0)
	staleRefPod.OwnerReferences[0].UID = "uid-old-rs"

	oldD := deployment("recreated", nil, nil)
	oldD.UID = "uid-old-deployment"
	staleDRS := replicaSet(oldD, "stale-d-rs", "1", t0)

	wrongAPIVersionPod := gatedPod(liveRS, "x", t0)
	wrongAPIVersionPod.OwnerReferences[0].APIVersion = "custom.io/v1"

	wrongAPIVersionRS := replicaSet(liveD, "wrong-api-rs", "1", t0)
	wrongAPIVersionRS.OwnerReferences[0].APIVersion = "custom.io/v1"

	cases := []struct {
		name string
		objs []client.Object
	}{
		{"bare Pod", []client.Object{gatedPod(nil, "x", t0)}},
		{"StatefulSet Pod", []client.Object{sts}},
		{"ReplicaSet without Deployment", []client.Object{bareRS, gatedPod(bareRS, "x", t0)}},
		{"ReplicaSet missing", []client.Object{gatedPod(replicaSet(nil, "missing", "", t0), "x", t0)}},
		{"Deployment missing", []client.Object{orphanRS, gatedPod(orphanRS, "x", t0)}},
		{"ReplicaSet UID mismatch", []client.Object{liveD, liveRS, staleRefPod}},
		{"Deployment UID mismatch", []client.Object{liveD, staleDRS, gatedPod(staleDRS, "x", t0)}},
		{"ReplicaSet wrong APIVersion", []client.Object{liveD, liveRS, wrongAPIVersionPod}},
		{"Deployment wrong APIVersion", []client.Object{liveD, wrongAPIVersionRS, gatedPod(wrongAPIVersionRS, "x", t0)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture(nil, tc.objs...)
			if res := f.reconcileAt(t, "x", 4*time.Second); res.RequeueAfter != 6*time.Second {
				t.Errorf("within grace RequeueAfter = %s, want 6s", res.RequeueAfter)
			}
			if !HasGate(getPod(t, f.c, "x")) {
				t.Fatal("released within the owner grace period")
			}
			if res := f.reconcileAt(t, "x", ownerGrace); res != (reconcile.Result{}) {
				t.Errorf("after grace result = %+v", res)
			}
			assertReleasedNone(t, f.c, "x")
			evs := drain(f.rec)
			if len(evs) != 1 || !strings.HasPrefix(evs[0], "Normal Released owner is not a Deployment's ReplicaSet") {
				t.Errorf("events = %q", evs)
			}
		})
	}
}

func TestGateNotGatedOrMissing(t *testing.T) {
	f := newGateFixture(nil, releasedPod(nil, "done", t0, policy.CapacitySpot))
	f.r.warned.Store(types.NamespacedName{Namespace: testNS, Name: "done"}, struct{}{})
	if res := f.reconcileAt(t, "done", time.Hour); res != (reconcile.Result{}) {
		t.Errorf("result = %+v", res)
	}
	if _, ok := f.r.warned.Load(types.NamespacedName{Namespace: testNS, Name: "done"}); ok {
		t.Error("warned entry not cleared for an ungated Pod")
	}
	if res := f.reconcileAt(t, "nope", time.Hour); res != (reconcile.Result{}) {
		t.Errorf("missing Pod result = %+v", res)
	}
	if evs := drain(f.rec); len(evs) != 0 {
		t.Errorf("events = %q", evs)
	}
}

func TestGateReleaseConflictRequeues(t *testing.T) {
	funcs := &interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
		return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "p", errors.New("stale"))
	}}
	f := newGateFixture(funcs, deploymentPod()...)
	if res := f.reconcileAt(t, "p", 2*time.Minute); res.RequeueAfter != time.Second {
		t.Errorf("RequeueAfter = %s, want 1s", res.RequeueAfter)
	}
}

func TestGateReleaseNotFoundIsIgnored(t *testing.T) {
	funcs := &interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "p")
	}}
	f := newGateFixture(funcs, deploymentPod()...)
	f.now = t0.Add(2 * time.Minute)
	res, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "p"}})
	if err != nil || res != (reconcile.Result{}) {
		t.Errorf("Reconcile = %+v, %v; want done, nil", res, err)
	}
}

func TestGateOwnerLookupErrorIsReturned(t *testing.T) {
	funcs := &interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, isPod := obj.(*corev1.Pod); isPod {
			return c.Get(ctx, key, obj, opts...)
		}
		return errors.New("cache broken")
	}}
	f := newGateFixture(funcs, deploymentPod()...)
	f.now = t0.Add(30 * time.Second)
	if _, err := f.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "p"}}); err == nil {
		t.Error("want the owner lookup error returned")
	}
	if !HasGate(getPod(t, f.c, "p")) {
		t.Error("released on a transient lookup error")
	}
}

// warned entries must not outlive the Pod. In a running manager, a warned
// Pod that is then deleted while gated reaches Reconcile only as NotFound,
// where the UID is unknown, so its entry is never removed. (The same
// happens when the Deployment reconciler releases a warned Pod: the gate
// predicate filters the update, so the entry is not removed either.)
func TestGateWarnedEntryRemovedWhenPodDeleted(t *testing.T) {
	f := newGateFixture(nil, deploymentPod()...)
	f.reconcileAt(t, "p", 70*time.Second)
	if err := f.c.Delete(context.Background(), getPod(t, f.c, "p")); err != nil {
		t.Fatal(err)
	}
	f.reconcileAt(t, "p", 75*time.Second)
	if _, ok := f.r.warned.Load(types.NamespacedName{Namespace: testNS, Name: "p"}); ok {
		t.Error("warned entry kept for a deleted Pod")
	}
}
