package controller

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/weidussx/ballast/internal/policy"
)

const testNS = "shop"

var t0 = time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// The same extractors SetupIndexes registers on the manager.
func podRSIndex(o client.Object) []string {
	if ref := metav1.GetControllerOf(o); ref != nil && ref.Kind == "ReplicaSet" {
		return []string{ref.Name}
	}
	return nil
}

func rsDeploymentIndex(o client.Object) []string {
	if ref := metav1.GetControllerOf(o); ref != nil && ref.Kind == "Deployment" {
		return []string{ref.Name}
	}
	return nil
}

func newClient(funcs *interceptor.Funcs, objs ...client.Object) client.WithWatch {
	b := fake.NewClientBuilder().
		WithIndex(&corev1.Pod{}, IndexPodReplicaSet, podRSIndex).
		WithIndex(&appsv1.ReplicaSet{}, IndexReplicaSetDeployment, rsDeploymentIndex).
		WithObjects(objs...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	return b.Build()
}

func controllerRef(apiVersion, kind, name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: name, UID: uid, Controller: ptr(true), BlockOwnerDeletion: ptr(true)}
}

func deployment(name string, replicas *int32, annotations map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name, UID: types.UID("uid-" + name)},
		Spec: appsv1.DeploymentSpec{
			Replicas: replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}, Annotations: annotations},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}}},
			},
		},
	}
}

func replicaSet(d *appsv1.Deployment, name, revision string, created time.Time) *appsv1.ReplicaSet {
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNS, Name: name, UID: types.UID("uid-" + name),
			CreationTimestamp: metav1.NewTime(created),
		},
	}
	if revision != "" {
		rs.Annotations = map[string]string{policy.RevisionAnnotation: revision}
	}
	if d != nil {
		rs.OwnerReferences = []metav1.OwnerReference{controllerRef("apps/v1", "Deployment", d.Name, d.UID)}
	}
	return rs
}

func gatedPod(rs *appsv1.ReplicaSet, name string, created time.Time) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNS, Name: name, UID: types.UID("uid-" + name),
			CreationTimestamp: metav1.NewTime(created),
			Labels:            map[string]string{"app": "web", policy.LabelCapacity: string(policy.CapacityPending)},
			Annotations:       map[string]string{policy.AnnotationOnDemand: "2"},
		},
		Spec: corev1.PodSpec{
			SchedulingGates: []corev1.PodSchedulingGate{{Name: policy.SchedulingGate}},
			Containers:      []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}},
		},
	}
	if rs != nil {
		p.OwnerReferences = []metav1.OwnerReference{controllerRef("apps/v1", "ReplicaSet", rs.Name, rs.UID)}
	}
	return p
}

func releasedPod(rs *appsv1.ReplicaSet, name string, created time.Time, c policy.Capacity) *corev1.Pod {
	p := gatedPod(rs, name, created)
	p.Spec.SchedulingGates = nil
	p.Labels[policy.LabelCapacity] = string(c)
	return p
}

func getPod(t *testing.T, c client.Client, name string) *corev1.Pod {
	t.Helper()
	var p corev1.Pod
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: name}, &p); err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return &p
}

func drain(r *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-r.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func newReleaser(c client.Client, rec events.EventRecorder, now time.Time) *Releaser {
	return &Releaser{Client: c, Recorder: rec, Fallback: policy.ProvisionerEKS, DeletionCost: 100, Now: func() time.Time { return now }}
}

// metricValue reads a gauge or counter from the controller-runtime registry;
// ok is false when no series matches.
func metricValue(name string, labels map[string]string) (float64, bool) {
	fams, err := crmetrics.Registry.Gather()
	if err != nil {
		panic(err)
	}
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if !hasLabels(m.GetLabel(), labels) {
				continue
			}
			if g := m.GetGauge(); g != nil {
				return g.GetValue(), true
			}
			if c := m.GetCounter(); c != nil {
				return c.GetValue(), true
			}
		}
	}
	return 0, false
}

// hasLabels reports whether a series' label pairs include every wanted label.
func hasLabels[P interface {
	GetName() string
	GetValue() string
}](pairs []P, want map[string]string) bool {
	got := make(map[string]string, len(pairs))
	for _, l := range pairs {
		got[l.GetName()] = l.GetValue()
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
