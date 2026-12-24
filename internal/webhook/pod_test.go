package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/weidussx/ballast/internal/metrics"
	"github.com/weidussx/ballast/internal/policy"
)

func owner(kind, apiVersion string, controller bool) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: "x", UID: "u", Controller: &controller}
}

func pod(annotated bool, owners ...metav1.OwnerReference) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "web-", Namespace: "default", OwnerReferences: owners},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}}},
	}
	if annotated {
		p.Annotations = map[string]string{policy.AnnotationOnDemand: "2"}
	}
	return p
}

func TestCandidate(t *testing.T) {
	rs := owner("ReplicaSet", "apps/v1", true)
	cases := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{"annotated ReplicaSet Pod", pod(true, rs), true},
		{"annotation with empty value still opts in", func() *corev1.Pod {
			p := pod(false, rs)
			p.Annotations = map[string]string{policy.AnnotationOnDemand: ""}
			return p
		}(), true},
		{"ReplicaSet owner alongside a non-controller owner", pod(true, owner("ConfigMap", "v1", false), rs), true},
		{"no annotation", pod(false, rs), false},
		{"only the others annotation", func() *corev1.Pod {
			p := pod(false, rs)
			p.Annotations = map[string]string{policy.AnnotationOthers: "spot-only"}
			return p
		}(), false},
		{"StatefulSet", pod(true, owner("StatefulSet", "apps/v1", true)), false},
		{"Job", pod(true, owner("Job", "batch/v1", true)), false},
		{"DaemonSet", pod(true, owner("DaemonSet", "apps/v1", true)), false},
		{"bare Pod", pod(true), false},
		{"ReplicaSet owner that is not the controller", pod(true, owner("ReplicaSet", "apps/v1", false)), false},
		{"ReplicaSet from another API group", pod(true, owner("ReplicaSet", "example.com/v1", true)), false},
	}
	for _, tc := range cases {
		if got := Candidate(tc.pod); got != tc.want {
			t.Errorf("%s: Candidate = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGate(t *testing.T) {
	p := pod(true, owner("ReplicaSet", "apps/v1", true))
	p.Labels = map[string]string{"app": "web"}
	p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example.com/other"}}

	Gate(p)
	Gate(p) // idempotent

	wantGates := []corev1.PodSchedulingGate{{Name: "example.com/other"}, {Name: policy.SchedulingGate}}
	if !reflect.DeepEqual(p.Spec.SchedulingGates, wantGates) {
		t.Errorf("gates = %+v, want %+v", p.Spec.SchedulingGates, wantGates)
	}
	wantLabels := map[string]string{"app": "web", policy.LabelCapacity: "pending"}
	if !reflect.DeepEqual(p.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", p.Labels, wantLabels)
	}

	bare := &corev1.Pod{}
	Gate(bare)
	if len(bare.Spec.SchedulingGates) != 1 || bare.Labels[policy.LabelCapacity] != "pending" {
		t.Errorf("Gate on empty Pod = %+v", bare)
	}
}

type fakeLeader struct {
	fresh bool
	err   error
	calls int
}

func (f *fakeLeader) Fresh(context.Context) (bool, error) {
	f.calls++
	return f.fresh, f.err
}

func request(t *testing.T, op admissionv1.Operation, p *corev1.Pod) admission.Request {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       "req-1",
		Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
		Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "pods"},
		Namespace: "default",
		Operation: op,
		Object:    runtime.RawExtension{Raw: raw},
	}}
}

func gater(l LeaderChecker) *PodGater {
	return &PodGater{Decoder: admission.NewDecoder(clientgoscheme.Scheme), Leader: l}
}

// count reads ballast_webhook_requests_total{result} from the
// controller-runtime registry, where metrics registers it.
func count(result string) float64 {
	fams, err := crmetrics.Registry.Gather()
	if err != nil {
		panic(err)
	}
	for _, f := range fams {
		if f.GetName() != "ballast_webhook_requests_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "result" && l.GetValue() == result {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// applyPatch applies the response's JSON patch (add/replace only, which is
// all PatchResponseFromRaw produces for these Pods) to p's JSON.
func applyPatch(t *testing.T, p *corev1.Pod, resp admission.Response) *corev1.Pod {
	t.Helper()
	raw, _ := json.Marshal(p)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, op := range resp.Patches {
		if op.Operation != "add" && op.Operation != "replace" {
			t.Fatalf("unexpected patch op %+v", op)
		}
		tokens := pointerTokens(op.Path)
		cur := descend(doc, tokens[:len(tokens)-1])
		parent, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("patch into %T at %s not supported by this helper", cur, op.Path)
		}
		parent[tokens[len(tokens)-1]] = op.Value
	}
	out, _ := json.Marshal(doc)
	var got corev1.Pod
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

// pointerTokens splits a JSON Pointer (RFC 6901) into unescaped tokens.
func pointerTokens(path string) []string {
	tokens := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i := range tokens {
		tokens[i] = strings.ReplaceAll(strings.ReplaceAll(tokens[i], "~1", "/"), "~0", "~")
	}
	return tokens
}

// descend follows tokens from doc through JSON objects and arrays.
func descend(doc any, tokens []string) any {
	cur := doc
	for _, k := range tokens {
		switch c := cur.(type) {
		case map[string]any:
			cur = c[k]
		case []any:
			i, _ := strconv.Atoi(k)
			cur = c[i]
		}
	}
	return cur
}

func TestHandleGatesCandidate(t *testing.T) {
	l := &fakeLeader{fresh: true}
	p := pod(true, owner("ReplicaSet", "apps/v1", true))
	p.Labels = map[string]string{"app": "web"}
	before := count(metrics.WebhookGated)

	resp := gater(l).Handle(context.Background(), request(t, admissionv1.Create, p))
	if !resp.Allowed {
		t.Fatalf("not allowed: %+v", resp.Result)
	}
	if len(resp.Patches) == 0 {
		t.Fatal("no patch for a candidate with a fresh lease")
	}
	if resp.PatchType == nil || *resp.PatchType != admissionv1.PatchTypeJSONPatch {
		t.Errorf("PatchType = %v, want JSONPatch", resp.PatchType)
	}
	if resp.Result == nil || resp.Result.Code != 200 {
		t.Errorf("Result = %+v, want code 200", resp.Result)
	}
	got := applyPatch(t, p, resp)
	if !reflect.DeepEqual(got.Spec.SchedulingGates, []corev1.PodSchedulingGate{{Name: policy.SchedulingGate}}) {
		t.Errorf("gates after patch = %+v", got.Spec.SchedulingGates)
	}
	if got.Labels[policy.LabelCapacity] != "pending" || got.Labels["app"] != "web" {
		t.Errorf("labels after patch = %v", got.Labels)
	}
	if l.calls != 1 {
		t.Errorf("leader checked %d times, want 1", l.calls)
	}
	if count(metrics.WebhookGated)-before != 1 {
		t.Error("gated counter not incremented")
	}
}

func TestHandleKeepsOtherGates(t *testing.T) {
	p := pod(true, owner("ReplicaSet", "apps/v1", true))
	p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example.com/other"}}
	resp := gater(&fakeLeader{fresh: true}).Handle(context.Background(), request(t, admissionv1.Create, p))
	for _, op := range resp.Patches {
		if op.Operation == "remove" || (op.Operation == "replace" && strings.Contains(op.Path, "schedulingGates/0")) {
			t.Errorf("patch touches the existing gate: %+v", op)
		}
	}
	if len(resp.Patches) == 0 {
		t.Fatal("no patch")
	}
}

func TestHandleNoPatch(t *testing.T) {
	rs := owner("ReplicaSet", "apps/v1", true)
	cases := []struct {
		name       string
		op         admissionv1.Operation
		pod        *corev1.Pod
		leader     *fakeLeader
		metric     string
		wantLeader bool
	}{
		{"stale lease", admissionv1.Create, pod(true, rs), &fakeLeader{fresh: false}, metrics.WebhookStaleLeader, true},
		{"lease error", admissionv1.Create, pod(true, rs), &fakeLeader{fresh: true, err: errors.New("boom")}, metrics.WebhookStaleLeader, true},
		{"non-candidate", admissionv1.Create, pod(false, rs), &fakeLeader{fresh: true}, metrics.WebhookSkipped, false},
		{"StatefulSet Pod", admissionv1.Create, pod(true, owner("StatefulSet", "apps/v1", true)), &fakeLeader{fresh: true}, metrics.WebhookSkipped, false},
		{"UPDATE", admissionv1.Update, pod(true, rs), &fakeLeader{fresh: true}, metrics.WebhookSkipped, false},
		{"DELETE", admissionv1.Delete, pod(true, rs), &fakeLeader{fresh: true}, metrics.WebhookSkipped, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := count(tc.metric)
			resp := gater(tc.leader).Handle(context.Background(), request(t, tc.op, tc.pod))
			if !resp.Allowed {
				t.Errorf("not allowed: %+v", resp.Result)
			}
			if len(resp.Patches) != 0 || resp.PatchType != nil {
				t.Errorf("patch = %+v, want none", resp.Patches)
			}
			if (tc.leader.calls > 0) != tc.wantLeader {
				t.Errorf("leader calls = %d, want called=%v", tc.leader.calls, tc.wantLeader)
			}
			if count(tc.metric)-before != 1 {
				t.Errorf("%s counter not incremented", tc.metric)
			}
		})
	}
}

func TestHandleUndecodableAdmitsUnchanged(t *testing.T) {
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: []byte("{not json")},
	}}
	before := count(metrics.WebhookError)
	l := &fakeLeader{fresh: true}
	resp := gater(l).Handle(context.Background(), req)
	if !resp.Allowed || len(resp.Patches) != 0 {
		t.Errorf("resp = %+v, want allowed without patch", resp)
	}
	if l.calls != 0 {
		t.Error("leader consulted for an undecodable Pod")
	}
	if count(metrics.WebhookError)-before != 1 {
		t.Error("error counter not incremented")
	}
}

func TestHandleAlreadyGatedOnlyLabels(t *testing.T) {
	p := pod(true, owner("ReplicaSet", "apps/v1", true))
	Gate(p)
	resp := gater(&fakeLeader{fresh: true}).Handle(context.Background(), request(t, admissionv1.Create, p))
	if !resp.Allowed {
		t.Fatal("not allowed")
	}
	if len(resp.Patches) != 0 {
		t.Errorf("patch = %+v, want none for an already-gated Pod", resp.Patches)
	}
}
