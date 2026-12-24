package apisemantics

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/weidussx/ballast/internal/envtestutil"
)

const ballastSAUser = "system:serviceaccount:kube-system:ballast"

// loadBallastPodsPolicy reads the real ballast-pods ValidatingAdmissionPolicy
// from charts/ballast/templates/admissionpolicy.yaml, substituting only its
// metadata and matchCondition Helm expressions so the exact CEL variables and
// validations shipped by the chart are compiled and enforced by kube-apiserver.
func loadBallastPodsPolicy(t *testing.T) *admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "charts", "ballast", "templates", "admissionpolicy.yaml"))
	if err != nil {
		t.Fatalf("read admissionpolicy.yaml: %v", err)
	}
	text := string(raw)
	start := strings.Index(text, "apiVersion: admissionregistration.k8s.io/v1\nkind: ValidatingAdmissionPolicy\nmetadata:\n  name: {{ include \"ballast.fullname\" . }}-pods")
	if start < 0 {
		t.Fatal("could not locate ballast-pods policy in admissionpolicy.yaml")
	}
	doc := text[start:]
	if end := strings.Index(doc, "\n{{- if eq $tlsMode"); end > 0 {
		doc = doc[:end]
	} else if end := strings.Index(doc, "\n---"); end > 0 {
		doc = doc[:end]
	}
	replacer := strings.NewReplacer(
		`name: {{ include "ballast.fullname" . }}-pods`, "name: ballast-pods",
		`{{- include "ballast.labels" . | nindent 4 }}`, "app.kubernetes.io/name: ballast",
		`expression: {{ $match | quote }}`, fmt.Sprintf("expression: %q", "request.userInfo.username == '"+ballastSAUser+"'"),
	)
	rendered := replacer.Replace(doc)
	if strings.Contains(rendered, "{{") {
		t.Fatalf("unexpected unresolved template expression in ballast-pods policy:\n%s", rendered)
	}
	var pol admissionregistrationv1.ValidatingAdmissionPolicy
	if err := yaml.Unmarshal([]byte(rendered), &pol); err != nil {
		t.Fatalf("unmarshal ballast-pods policy: %v\n%s", err, rendered)
	}
	return &pol
}

func TestBallastPodsAdmissionPolicy(t *testing.T) {
	_, cfg := envtestutil.Start(t, nil)
	adminCS := kubernetes.NewForConfigOrDie(cfg)
	ballastCfg := rest.CopyConfig(cfg)
	ballastCfg.Impersonate = rest.ImpersonationConfig{UserName: ballastSAUser}
	ballastCS := kubernetes.NewForConfigOrDie(ballastCfg)
	ctx := context.Background()

	// Grant Ballast's ServiceAccount the same Pod patch RBAC the chart creates
	// so requests reach the ValidatingAdmissionPolicy rather than stopping at RBAC.
	if _, err := adminCS.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "ballast-pod-patcher"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""},
			Resources: []string{"pods"},
			Verbs:     []string{"get", "patch"},
		}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ClusterRole: %v", err)
	}
	if _, err := adminCS.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ballast-pod-patcher"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "ballast-pod-patcher"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "ballast", Namespace: "kube-system"}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ClusterRoleBinding: %v", err)
	}

	pol := loadBallastPodsPolicy(t)
	if _, err := adminCS.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, pol, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ValidatingAdmissionPolicy (CEL compile/validation failed): %v", err)
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ballast-pods"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        pol.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	if _, err := adminCS.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ValidatingAdmissionPolicyBinding: %v", err)
	}

	// Wait until the API server's admission informer observes the policy+binding.
	probe := basePod("vap-probe")
	if _, err := adminCS.CoreV1().Pods("default").Create(ctx, probe, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create probe pod: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := ballastCS.CoreV1().Pods("default").Patch(ctx, probe.Name, types.MergePatchType,
			[]byte(`{"spec":{"containers":[{"name":"app","image":"example.invalid/evil:1"}]}}`),
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		if err != nil && strings.Contains(err.Error(), "ballast-pods") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ValidatingAdmissionPolicy ballast-pods did not activate in time (last err: %v)", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	existingPodAffinity := &corev1.PodAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 50,
			PodAffinityTerm: corev1.PodAffinityTerm{
				TopologyKey:   "kubernetes.io/hostname",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			},
		}},
	}
	existingPodAntiAffinity := &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{
				TopologyKey:   "topology.kubernetes.io/zone",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			},
		}},
	}

	cases := []struct {
		name      string
		mutate    func(*corev1.Pod)
		gated     bool
		patch     string
		wantAllow bool
		wantMsg   string
	}{
		{
			name:  "real Ballast release patch on gated pod without prior affinity",
			gated: true,
			mutate: func(p *corev1.Pod) {
				p.Labels = map[string]string{"ballast.io/capacity": "pending"}
			},
			patch: `{"metadata":{"labels":{"ballast.io/capacity":"on-demand"},"annotations":{"controller.kubernetes.io/pod-deletion-cost":"100"}},` +
				`"spec":{"schedulingGates":null,"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[` +
				`{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["on-demand"]}]},` +
				`{"matchExpressions":[{"key":"eks.amazonaws.com/capacityType","operator":"In","values":["ON_DEMAND"]}]}]}}}}}`,
			wantAllow: true,
		},
		{
			name:  "real Ballast release patch preserving existing podAffinity and podAntiAffinity",
			gated: true,
			mutate: func(p *corev1.Pod) {
				p.Labels = map[string]string{"ballast.io/capacity": "pending"}
				p.Spec.Affinity = &corev1.Affinity{
					PodAffinity:     existingPodAffinity,
					PodAntiAffinity: existingPodAntiAffinity,
				}
			},
			patch: `{"metadata":{"labels":{"ballast.io/capacity":"spot"}},` +
				`"spec":{"schedulingGates":null,"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[` +
				`{"weight":100,"preference":{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["spot"]}]}}]}}}}`,
			wantAllow: true,
		},
		{
			name:      "adding podAffinity while gated is denied",
			gated:     true,
			patch:     `{"spec":{"affinity":{"podAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":100,"podAffinityTerm":{"topologyKey":"kubernetes.io/hostname","labelSelector":{"matchLabels":{"app":"target"}}}}]}}}}`,
			wantAllow: false,
		},
		{
			name:      "adding podAntiAffinity while gated is denied",
			gated:     true,
			patch:     `{"spec":{"affinity":{"podAntiAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":100,"podAffinityTerm":{"topologyKey":"kubernetes.io/hostname","labelSelector":{"matchLabels":{"app":"target"}}}}]}}}}`,
			wantAllow: false,
		},
		{
			name:  "modifying existing podAffinity while gated is denied",
			gated: true,
			mutate: func(p *corev1.Pod) {
				p.Spec.Affinity = &corev1.Affinity{PodAffinity: existingPodAffinity}
			},
			patch:     `{"spec":{"affinity":{"podAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":100,"podAffinityTerm":{"topologyKey":"kubernetes.io/hostname","labelSelector":{"matchLabels":{"app":"other"}}}}]}}}}`,
			wantAllow: false,
		},
		{
			name:  "removing existing podAntiAffinity while gated is denied",
			gated: true,
			mutate: func(p *corev1.Pod) {
				p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: existingPodAntiAffinity}
			},
			patch:     `{"spec":{"affinity":{"podAntiAffinity":null}}}`,
			wantAllow: false,
		},
		{
			name:      "setting unrelated label is denied by ballast-pods",
			gated:     true,
			patch:     `{"metadata":{"labels":{"evil":"true"}}}`,
			wantAllow: false,
			wantMsg:   "ballast-pods",
		},
		{
			name:      "changing nodeAffinity on ungated pod is denied",
			gated:     false,
			patch:     `{"spec":{"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":100,"preference":{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["spot"]}]}}]}}}}`,
			wantAllow: false,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := basePod(fmt.Sprintf("vap-%d", i))
			if !tc.gated {
				pod.Spec.SchedulingGates = nil
			}
			if tc.mutate != nil {
				tc.mutate(pod)
			}
			if _, err := adminCS.CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create pod: %v", err)
			}
			_, err := ballastCS.CoreV1().Pods("default").Patch(ctx, pod.Name, types.MergePatchType, []byte(tc.patch), metav1.PatchOptions{})
			if tc.wantAllow && err != nil {
				t.Fatalf("expected policy to allow patch, got: %v", err)
			}
			if !tc.wantAllow {
				if err == nil {
					t.Fatal("expected policy to deny patch, but it was allowed")
				}
				if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("error = %v, want message containing %q", err, tc.wantMsg)
				}
			}
		})
	}
}

// TestBallastPodsPodAffinityCEL evaluates the podAffinity/podAntiAffinity CEL
// validation rule from charts/ballast/templates/admissionpolicy.yaml directly,
// independent of kube-apiserver's built-in Pod update validation, to prove the
// policy rule itself rejects podAffinity and podAntiAffinity changes while
// allowing nodeAffinity changes on gated Pods.
func TestBallastPodsPodAffinityCEL(t *testing.T) {
	pol := loadBallastPodsPolicy(t)
	var expr string
	for _, v := range pol.Spec.Validations {
		if strings.Contains(v.Expression, "podAffinity") {
			expr = v.Expression
			break
		}
	}
	if expr == "" {
		t.Fatal("podAffinity validation rule not found in ballast-pods policy")
	}

	env, err := cel.NewEnv(
		cel.OptionalTypes(),
		cel.Variable("object", cel.DynType),
		cel.Variable("oldObject", cel.DynType),
	)
	if err != nil {
		t.Fatalf("cel.NewEnv: %v", err)
	}
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		t.Fatalf("compile CEL %q: %v", expr, iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		t.Fatalf("cel.Program: %v", err)
	}

	toMap := func(p *corev1.Pod) map[string]any {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	podAff := &corev1.PodAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight:          50,
			PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "kubernetes.io/hostname"},
		}},
	}
	podAntiAff := &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight:          100,
			PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "topology.kubernetes.io/zone"},
		}},
	}
	nodeAff := &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{term("karpenter.sh/capacity-type", "on-demand")},
		},
	}

	cases := []struct {
		name      string
		oldAff    *corev1.Affinity
		newAff    *corev1.Affinity
		wantAllow bool
	}{
		{
			name:      "no affinity to nodeAffinity only",
			oldAff:    nil,
			newAff:    &corev1.Affinity{NodeAffinity: nodeAff},
			wantAllow: true,
		},
		{
			name:      "preserving podAffinity and podAntiAffinity while adding nodeAffinity",
			oldAff:    &corev1.Affinity{PodAffinity: podAff, PodAntiAffinity: podAntiAff},
			newAff:    &corev1.Affinity{NodeAffinity: nodeAff, PodAffinity: podAff, PodAntiAffinity: podAntiAff},
			wantAllow: true,
		},
		{
			name:      "adding podAffinity",
			oldAff:    nil,
			newAff:    &corev1.Affinity{PodAffinity: podAff},
			wantAllow: false,
		},
		{
			name:      "adding podAntiAffinity",
			oldAff:    nil,
			newAff:    &corev1.Affinity{PodAntiAffinity: podAntiAff},
			wantAllow: false,
		},
		{
			name:   "modifying podAffinity",
			oldAff: &corev1.Affinity{PodAffinity: podAff},
			newAff: &corev1.Affinity{PodAffinity: &corev1.PodAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight:          99,
					PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "kubernetes.io/hostname"},
				}},
			}},
			wantAllow: false,
		},
		{
			name:      "removing podAntiAffinity",
			oldAff:    &corev1.Affinity{PodAntiAffinity: podAntiAff},
			newAff:    &corev1.Affinity{NodeAffinity: nodeAff},
			wantAllow: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldPod := basePod("old")
			oldPod.Spec.Affinity = tc.oldAff
			newPod := basePod("new")
			newPod.Spec.Affinity = tc.newAff
			out, _, err := prg.Eval(map[string]any{
				"oldObject": toMap(oldPod),
				"object":    toMap(newPod),
			})
			if err != nil {
				t.Fatalf("CEL eval error: %v", err)
			}
			got, ok := out.Value().(bool)
			if !ok {
				t.Fatalf("CEL returned non-bool %T (%v)", out.Value(), out.Value())
			}
			if got != tc.wantAllow {
				t.Errorf("CEL eval = %v, want %v", got, tc.wantAllow)
			}
		})
	}
}
