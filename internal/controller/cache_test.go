package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weidussx/ballast/internal/policy"
)

func bulky(m *metav1.ObjectMeta) {
	m.Labels = map[string]string{"app": "web", "team": "shop"}
	m.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationUpdate}}
	m.Finalizers = []string{"example.com/keep"}
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	m.Annotations["kubectl.kubernetes.io/last-applied-configuration"] = strings.Repeat("x", 100000)
	m.Generation = 3
	m.ResourceVersion = "42"
	m.DeletionTimestamp = ptr(metav1.NewTime(t0.Add(time.Hour)))
}

func TestTransformDeployment(t *testing.T) {
	d := deployment("web", ptr[int32](5), map[string]string{
		policy.AnnotationOnDemand: "30%",
		policy.AnnotationOthers:   "spot-only",
		"prometheus.io/scrape":    "true",
	})
	bulky(&d.ObjectMeta)
	d.CreationTimestamp = metav1.NewTime(t0)
	d.Spec.Template.Labels["big"] = strings.Repeat("y", 60)
	d.Status.Replicas = 5

	got, err := TransformDeployment(d)
	if err != nil {
		t.Fatal(err)
	}
	out := got.(*appsv1.Deployment)
	want := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "web", UID: "uid-web", ResourceVersion: "42", Generation: 3,
			CreationTimestamp: metav1.NewTime(t0), DeletionTimestamp: d.DeletionTimestamp},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr[int32](5),
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				policy.AnnotationOnDemand: "30%",
				policy.AnnotationOthers:   "spot-only",
			}}},
		},
	}
	if !equalJSON(t, out, want) {
		t.Errorf("TransformDeployment =\n%s\nwant\n%s", mustJSON(t, out), mustJSON(t, want))
	}

	// Not opted in: no template annotations at all.
	plain, _ := TransformDeployment(deployment("plain", nil, map[string]string{"a": "b"}))
	if a := plain.(*appsv1.Deployment).Spec.Template.Annotations; a != nil {
		t.Errorf("annotations kept: %v", a)
	}
}

// An over-long Ballast annotation is invalid whatever it holds; the cache
// keeps a short copy that is still invalid, so the outcome is the same and
// the memory isn't spent.
func TestTransformDeploymentTruncatesLongBallastValues(t *testing.T) {
	long := strings.Repeat("0", policy.MaxAnnotationValue) + "2"
	others := strings.Repeat("z", 100000)
	d := deployment("web", nil, map[string]string{policy.AnnotationOnDemand: long, policy.AnnotationOthers: others})
	got, _ := TransformDeployment(d)
	ann := got.(*appsv1.Deployment).Spec.Template.Annotations
	for k, orig := range map[string]string{policy.AnnotationOnDemand: long, policy.AnnotationOthers: others} {
		if v := ann[k]; len(v) > policy.MaxQuotedValue+len("…") {
			t.Errorf("%s kept %d bytes", k, len(v))
		}
		if k == policy.AnnotationOnDemand {
			_, origErr := policy.ParseFloor(orig)
			_, cachedErr := policy.ParseFloor(ann[k])
			if origErr == nil || cachedErr == nil {
				t.Errorf("on-demand: original err=%v, cached err=%v; both must be invalid", origErr, cachedErr)
			}
		} else if _, err := policy.ParseOthers(ann[k]); err == nil {
			t.Error("truncated others parsed as valid")
		}
	}
}

func TestTransformReplicaSet(t *testing.T) {
	d := deployment("web", nil, nil)
	rs := replicaSet(d, "web-1", "7", t0)
	bulky(&rs.ObjectMeta)
	// A non-controller owner is dropped; the controller one is kept.
	rs.OwnerReferences = append([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "uid-x"}}, rs.OwnerReferences...)
	rs.Spec.Replicas = ptr[int32](3)
	rs.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}
	rs.Spec.Template = d.Spec.Template
	rs.Status.Replicas = 2
	rs.Status.ReadyReplicas = 1

	got, err := TransformReplicaSet(rs)
	if err != nil {
		t.Fatal(err)
	}
	out := got.(*appsv1.ReplicaSet)
	want := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "web-1", UID: "uid-web-1", ResourceVersion: "42", Generation: 3,
			CreationTimestamp: metav1.NewTime(t0), DeletionTimestamp: rs.DeletionTimestamp,
			OwnerReferences: []metav1.OwnerReference{controllerRef("apps/v1", "Deployment", "web", "uid-web")},
			Annotations:     map[string]string{policy.RevisionAnnotation: "7"}},
		Spec:   appsv1.ReplicaSetSpec{Replicas: ptr[int32](3)},
		Status: appsv1.ReplicaSetStatus{Replicas: 2},
	}
	if !equalJSON(t, out, want) {
		t.Errorf("TransformReplicaSet =\n%s\nwant\n%s", mustJSON(t, out), mustJSON(t, want))
	}

	// No controller, no revision: nothing extra kept. An absurd revision is
	// dropped (it parses as revision 0 either way).
	bare := replicaSet(nil, "bare", strings.Repeat("1", 1000), t0)
	got, _ = TransformReplicaSet(bare)
	if o := got.(*appsv1.ReplicaSet); o.OwnerReferences != nil || o.Annotations != nil {
		t.Errorf("bare RS kept owners=%v annotations=%v", o.OwnerReferences, o.Annotations)
	}
}

func TestTransformsPassOtherObjectsThrough(t *testing.T) {
	tomb := toolscache.DeletedFinalStateUnknown{Key: "shop/web", Obj: deployment("web", nil, nil)}
	pod := gatedPod(nil, "p", t0)
	for _, f := range []toolscache.TransformFunc{TransformDeployment, TransformReplicaSet} {
		if mustTransform(t, f, pod) != any(pod) {
			t.Errorf("pod not passed through")
		}
		got := mustTransform(t, f, tomb)
		if _, ok := got.(toolscache.DeletedFinalStateUnknown); !ok {
			t.Errorf("tombstone changed to %T", got)
		}
	}
}

func mustTransform(t *testing.T, f toolscache.TransformFunc, in any) any {
	t.Helper()
	out, err := f(in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCacheOptions(t *testing.T) {
	opts, err := CacheOptions()
	if err != nil {
		t.Fatal(err)
	}
	if opts.DefaultTransform == nil {
		t.Error("managedFields not stripped by default")
	}
	var dep, rs, pod bool
	for o, by := range opts.ByObject {
		switch o.(type) {
		case *appsv1.Deployment:
			dep = by.Transform != nil
		case *appsv1.ReplicaSet:
			rs = by.Transform != nil
		case *corev1.Pod:
			pod = by.Label != nil && by.Label.String() == policy.LabelCapacity
		}
	}
	if !dep || !rs || !pod {
		t.Errorf("ByObject: deployment transform=%v, replicaset transform=%v, pod label selector=%v", dep, rs, pod)
	}
}

// The reconciler gives the same result on trimmed objects as on full ones:
// the transforms keep every field it reads.
func TestDeploymentReconcileOnTransformedObjects(t *testing.T) {
	d := deployment("web", ptr[int32](4), map[string]string{policy.AnnotationOnDemand: "50%", policy.AnnotationOthers: "spot-only"})
	rs1 := replicaSet(d, "web-1", "1", t0)
	rs2 := replicaSet(d, "web-2", "2", t0.Add(time.Minute))
	rs2.Status.Replicas = 3
	pods := []client.Object{
		releasedPod(rs2, "web-2-a", t0.Add(5*time.Second), policy.CapacityOnDemand),
		gatedPod(rs2, "web-2-b", t0.Add(10*time.Second)),
		gatedPod(rs2, "web-2-c", t0.Add(11*time.Second)),
		gatedPod(rs1, "web-1-x", t0),
	}
	td, _ := TransformDeployment(d)
	trs1, _ := TransformReplicaSet(rs1)
	trs2, _ := TransformReplicaSet(rs2)
	objs := append([]client.Object{td.(client.Object), trs1.(client.Object), trs2.(client.Object)}, pods...)
	f := newDeploymentFixture(nil, objs...)
	f.reconcile(t, "web")

	want := map[string]string{"web-2-a": "on-demand", "web-2-b": "on-demand", "web-2-c": "spot", "web-1-x": "spot"}
	for name, c := range want {
		p := getPod(t, f.c, name)
		if HasGate(p) || p.Labels[policy.LabelCapacity] != c {
			t.Errorf("%s gated=%v capacity=%q, want %s", name, HasGate(p), p.Labels[policy.LabelCapacity], c)
		}
	}
	if got := requiredValues(getPod(t, f.c, "web-2-c")); len(got) != 2 {
		t.Errorf("spot-only lost in the cache: required=%v", got)
	}
	if v, _ := metricValue("ballast_floor_target", map[string]string{"namespace": testNS, "deployment": "web"}); v != 2 {
		t.Errorf("floor_target = %v, want 2", v)
	}
	// The Pod → Deployment mapping works through the trimmed ReplicaSet.
	if reqs := f.r.podToDeployment(t.Context(), getPod(t, f.c, "web-2-b")); len(reqs) != 1 || reqs[0].NamespacedName != (types.NamespacedName{Namespace: testNS, Name: "web"}) {
		t.Errorf("podToDeployment on trimmed RS = %+v", reqs)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func equalJSON(t *testing.T, a, b any) bool {
	t.Helper()
	return mustJSON(t, a) == mustJSON(t, b)
}
