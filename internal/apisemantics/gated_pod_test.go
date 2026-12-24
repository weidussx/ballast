// Package apisemantics pins down the kube-apiserver rules Ballast depends on.
//
// These tests are the envtest experiment from the v1 plan: they answer
// whether the scheduling gate can be removed and the capacity constraint
// added in one Pod patch, and which scheduling fields may change while a
// Pod is gated. docs/design.md ("Patch strategy") records the results. If a
// future Kubernetes release changes any of these rules, this test fails
// before the controller misbehaves.
package apisemantics

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/weidussx/ballast/internal/envtestutil"
)

const gate = "ballast.io/capacity"

func basePod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.PodSpec{
			SchedulingGates: []corev1.PodSchedulingGate{{Name: gate}},
			Containers:      []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}},
		},
	}
}

func requiredAffinity(terms ...corev1.NodeSelectorTerm) *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
	}}
}

func term(key string, values ...string) corev1.NodeSelectorTerm {
	return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
		Key: key, Operator: corev1.NodeSelectorOpIn, Values: values,
	}}}
}

func TestGatedPodPatchSemantics(t *testing.T) {
	_, cfg := envtestutil.Start(t, nil)
	cs := kubernetes.NewForConfigOrDie(cfg)
	ctx := context.Background()

	cases := []patchCase{
		{
			// The question the experiment exists for.
			name:  "remove gate and set required affinity in one patch",
			gated: true,
			patch: `{"spec":{"schedulingGates":null,"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[` +
				`{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["on-demand"]}]},` +
				`{"matchExpressions":[{"key":"eks.amazonaws.com/capacityType","operator":"In","values":["ON_DEMAND"]}]}]}}}}}`,
			allowed: true,
		},
		{
			name:  "remove gate and set preferred affinity in one patch",
			gated: true,
			patch: `{"spec":{"schedulingGates":null,"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[` +
				`{"weight":100,"preference":{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["spot"]}]}}]}}}}`,
			allowed: true,
		},
		{
			name:  "append to an existing preferred affinity list while gated",
			gated: true,
			mutate: func(p *corev1.Pod) {
				p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 10, Preference: term("topology.kubernetes.io/zone", "us-east-1a")}},
				}}
			},
			patch: `{"spec":{"schedulingGates":null,"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[` +
				`{"weight":10,"preference":{"matchExpressions":[{"key":"topology.kubernetes.io/zone","operator":"In","values":["us-east-1a"]}]}},` +
				`{"weight":100,"preference":{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["spot"]}]}}]}}}}`,
			allowed: true,
		},
		{
			name:    "set preferred affinity after the gate is gone",
			gated:   false,
			patch:   `{"spec":{"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":100,"preference":{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["spot"]}]}}]}}}}`,
			allowed: false,
		},
		{
			name:    "add nodeSelector key while gated",
			gated:   true,
			patch:   `{"spec":{"schedulingGates":null,"nodeSelector":{"karpenter.sh/capacity-type":"on-demand"}}}`,
			allowed: true,
		},
		{
			name:  "add an OR term to an existing required affinity while gated",
			gated: true,
			mutate: func(p *corev1.Pod) {
				p.Spec.Affinity = requiredAffinity(term("kubernetes.io/arch", "arm64"))
			},
			patch: `{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[` +
				`{"matchExpressions":[{"key":"kubernetes.io/arch","operator":"In","values":["arm64"]}]},` +
				`{"matchExpressions":[{"key":"eks.amazonaws.com/capacityType","operator":"In","values":["ON_DEMAND"]}]}]}}}}}`,
			allowed: false,
		},
		{
			name:  "add an expression to an existing required term while gated",
			gated: true,
			mutate: func(p *corev1.Pod) {
				p.Spec.Affinity = requiredAffinity(term("kubernetes.io/arch", "arm64"))
			},
			patch: `{"spec":{"schedulingGates":null,"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[` +
				`{"matchExpressions":[{"key":"kubernetes.io/arch","operator":"In","values":["arm64"]},` +
				`{"key":"karpenter.sh/capacity-type","operator":"In","values":["on-demand"]}]}]}}}}}`,
			allowed: true,
		},
		{
			name:    "add nodeSelector after the gate is gone",
			gated:   false,
			patch:   `{"spec":{"nodeSelector":{"karpenter.sh/capacity-type":"on-demand"}}}`,
			allowed: false,
		},
		{
			name:    "set pod-deletion-cost on an ungated Pod",
			gated:   false,
			patch:   `{"metadata":{"annotations":{"controller.kubernetes.io/pod-deletion-cost":"100"}}}`,
			allowed: true,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(ctx, t, cs, fmt.Sprintf("p%d", i))
		})
	}
}

type patchCase struct {
	name    string
	mutate  func(*corev1.Pod) // initial Pod spec tweaks
	gated   bool              // keep the gate on the created Pod
	patch   string            // JSON merge patch applied to the created Pod
	allowed bool
}

// run creates the Pod podName and checks that the API server accepts or
// rejects the patch as tc expects.
func (tc patchCase) run(ctx context.Context, t *testing.T, cs kubernetes.Interface, podName string) {
	t.Helper()
	pod := basePod(podName)
	if !tc.gated {
		pod.Spec.SchedulingGates = nil
	}
	if tc.mutate != nil {
		tc.mutate(pod)
	}
	if _, err := cs.CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err := cs.CoreV1().Pods("default").Patch(ctx, pod.Name, types.MergePatchType, []byte(tc.patch), metav1.PatchOptions{})
	t.Logf("patch error: %v", err)
	if tc.allowed && err != nil {
		t.Fatalf("expected the API server to accept the patch, got %v", err)
	}
	if !tc.allowed && err == nil {
		t.Fatal("expected the API server to reject the patch, it accepted it")
	}
}
