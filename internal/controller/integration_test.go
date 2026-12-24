package controller_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/weidussx/ballast/internal/controller"
	"github.com/weidussx/ballast/internal/envtestutil"
	"github.com/weidussx/ballast/internal/leader"
	"github.com/weidussx/ballast/internal/policy"
	ballastwebhook "github.com/weidussx/ballast/internal/webhook"
)

const (
	ns        = "default"
	leaseName = "ballast-leader"
	warnAfter = 1 * time.Second
	timeout   = 3 * time.Second
)

// webhookConfig mirrors charts/ballast's MutatingWebhookConfiguration,
// matchConditions included, so the API server's filtering is exercised too.
func webhookConfig() *admissionregistrationv1.MutatingWebhookConfiguration {
	return &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "ballast"},
		Webhooks: []admissionregistrationv1.MutatingWebhook{{
			Name:                    "pods.ballast.io",
			AdmissionReviewVersions: []string{"v1"},
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			FailurePolicy:           ptr.To(admissionregistrationv1.Ignore),
			TimeoutSeconds:          ptr.To[int32](5),
			ClientConfig:            admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Name: "ballast-webhook", Namespace: "kube-system", Path: ptr.To(ballastwebhook.Path)}},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
			}},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "has-on-demand-annotation", Expression: "has(object.metadata.annotations) && '" + policy.AnnotationOnDemand + "' in object.metadata.annotations"},
				{Name: "owned-by-replicaset", Expression: "has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(r, r.apiVersion == 'apps/v1' && r.kind == 'ReplicaSet' && has(r.controller) && r.controller)"},
			},
		}},
	}
}

type env struct {
	t      *testing.T
	c      client.Client
	cached client.Client // the manager's cache-backed client
}

func start(t *testing.T) *env {
	t.Helper()
	testEnv, cfg := envtestutil.Start(t, &envtest.WebhookInstallOptions{
		MutatingWebhooks: []*admissionregistrationv1.MutatingWebhookConfiguration{webhookConfig()},
	})
	wopts := testEnv.WebhookInstallOptions

	logs := &testWriter{t: t}
	ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(logs)))
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cacheOpts, err := controller.CacheOptions() // the production cache: label filter and transforms
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        "0",
		LeaderElection:                true,
		LeaderElectionID:              leaseName,
		LeaderElectionNamespace:       ns,
		LeaderElectionReleaseOnCancel: true,
		WebhookServer:                 webhook.NewServer(webhook.Options{Host: wopts.LocalServingHost, Port: wopts.LocalServingPort, CertDir: wopts.LocalServingCertDir}),
		Cache:                         cacheOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	// Stop the manager and wait for it before envtest shuts down, and stop
	// logging through t once the test is over (t.Log after that panics).
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(30 * time.Second):
		}
		logs.close()
	})

	mgr.GetWebhookServer().Register(ballastwebhook.Path, &webhook.Admission{Handler: &ballastwebhook.PodGater{
		Decoder: admission.NewDecoder(scheme),
		Leader:  &leader.Checker{Reader: mgr.GetAPIReader(), Namespace: ns, Name: leaseName, CacheFor: 200 * time.Millisecond},
	}})
	if err := controller.SetupIndexes(ctx, mgr); err != nil {
		t.Fatal(err)
	}
	rec := mgr.GetEventRecorder("ballast")
	rel := &controller.Releaser{Client: mgr.GetClient(), Recorder: rec, Fallback: policy.ProvisionerEKS, DeletionCost: 100}
	if err := (&controller.DeploymentReconciler{Client: mgr.GetClient(), Recorder: rec, Releaser: rel, MaxConcurrentReconciles: 4}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	if err := (&controller.GateReconciler{Client: mgr.GetClient(), Recorder: rec, Releaser: rel, WarnAfter: warnAfter, Timeout: timeout, MaxConcurrentReconciles: 4}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(stopped)
		if err := mgr.Start(ctx); err != nil {
			_, _ = logs.Write([]byte("manager stopped: " + err.Error()))
		}
	}()
	select {
	case <-mgr.Elected():
	case <-time.After(30 * time.Second):
		t.Fatal("manager never became leader")
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, c: c, cached: mgr.GetClient()}
	e.waitWebhookReady()
	return e
}

// testWriter sends logs to t until close, then drops them.
type testWriter struct {
	mu     sync.Mutex
	t      *testing.T
	closed bool
}

func (w *testWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.t.Log(string(p))
	}
	return len(p), nil
}

func (w *testWriter) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
}

// waitWebhookReady creates throwaway candidate Pods until one comes back
// gated: the webhook server is up and the Lease is visible to the checker.
func (e *env) waitWebhookReady() {
	e.t.Helper()
	d := e.deployment("probe", 1, map[string]string{policy.AnnotationOnDemand: "0"})
	rs := e.replicaSet(d, 1)
	deadline := time.Now().Add(30 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		p := e.pod(rs, fmt.Sprintf("probe-%d", i), nil)
		if controller.HasGate(p) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.t.Fatal("webhook never started gating Pods")
}

func (e *env) deployment(name string, replicas int32, ann map[string]string) *appsv1.Deployment {
	e.t.Helper()
	sel := map[string]string{"app": name}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: sel},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: sel, Annotations: ann},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}}},
			},
		},
	}
	if err := e.c.Create(context.Background(), d); err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *env) replicaSet(d *appsv1.Deployment, revision int) *appsv1.ReplicaSet {
	e.t.Helper()
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-r%d", d.Name, revision), Namespace: ns,
			Annotations:     map[string]string{policy.RevisionAnnotation: fmt.Sprint(revision)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: d.Spec.Replicas,
			Selector: d.Spec.Selector,
			Template: d.Spec.Template,
		},
	}
	if err := e.c.Create(context.Background(), rs); err != nil {
		e.t.Fatal(err)
	}
	return rs
}

// pod creates a Pod the way the ReplicaSet controller would (template
// annotations copied, controller owner reference) and returns the object as
// admitted, so the caller sees what the webhook did.
func (e *env) pod(owner client.Object, name string, mutate func(*corev1.Pod)) *corev1.Pod {
	e.t.Helper()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}}},
	}
	switch o := owner.(type) {
	case *appsv1.ReplicaSet:
		p.Annotations = o.Spec.Template.Annotations
		p.Labels = o.Spec.Template.Labels
		p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(o, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
	case *appsv1.StatefulSet:
		p.Annotations = o.Spec.Template.Annotations
		p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(o, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	}
	if mutate != nil {
		mutate(p)
	}
	if err := e.c.Create(context.Background(), p); err != nil {
		e.t.Fatal(err)
	}
	// Distinct creation timestamps (1 s resolution) keep oldest-first order
	// deterministic across Pods created by one test.
	time.Sleep(1100 * time.Millisecond)
	return p
}

// released waits until the named Pod has no Ballast gate and returns it.
func (e *env) released(name string, within time.Duration) *corev1.Pod {
	e.t.Helper()
	var p corev1.Pod
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &p); err != nil {
			e.t.Fatal(err)
		}
		if !controller.HasGate(&p) {
			return &p
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.t.Fatalf("pod %s still gated after %s", name, within)
	return nil
}

func capacity(p *corev1.Pod) policy.Capacity { return policy.Capacity(p.Labels[policy.LabelCapacity]) }

func requiredTerms(p *corev1.Pod) []corev1.NodeSelectorTerm {
	if p.Spec.Affinity == nil || p.Spec.Affinity.NodeAffinity == nil || p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	return p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
}

func preferredTerms(p *corev1.Pod) []corev1.PreferredSchedulingTerm {
	if p.Spec.Affinity == nil || p.Spec.Affinity.NodeAffinity == nil {
		return nil
	}
	return p.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
}

func TestBallastEndToEnd(t *testing.T) {
	e := start(t)
	// The steps share one API server and run in order: later steps read
	// objects that earlier ones created.
	steps := []struct {
		name string
		run  func(*env, *testing.T)
	}{
		{"floor then spot-preferred, then rollout refills the floor", (*env).floorThenRollout},
		{"spot-only writes required Spot affinity", (*env).spotOnly},
		{"existing required affinity is tightened with the fallback key", (*env).requiredAffinityTightened},
		{"invalid annotation releases with no constraint", (*env).invalidAnnotation},
		{"safety valve releases a Pod nobody decides for", (*env).safetyValve},
		{"the cache keeps trimmed Deployments and ReplicaSets", (*env).cacheTrimmed},
		{"StatefulSet Pods are not gated in v1", (*env).statefulSetNotGated},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			e.t = t
			step.run(e, t)
		})
	}
}

func (e *env) floorThenRollout(t *testing.T) {
	d := e.deployment("web", 3, map[string]string{policy.AnnotationOnDemand: "2"})
	rs1 := e.replicaSet(d, 1)
	for i := range 3 {
		if p := e.pod(rs1, fmt.Sprintf("web-a%d", i), nil); !controller.HasGate(p) || capacity(p) != policy.CapacityPending {
			t.Fatalf("pod %s not gated by the webhook: gates=%v labels=%v", p.Name, p.Spec.SchedulingGates, p.Labels)
		}
	}
	for i, want := range []policy.Capacity{policy.CapacityOnDemand, policy.CapacityOnDemand, policy.CapacitySpot} {
		p := e.released(fmt.Sprintf("web-a%d", i), 15*time.Second)
		checkReleasedAs(t, p, want)
	}

	// Rollout: the new ReplicaSet fills its own floor even though the old
	// one already runs two On-Demand Pods (up to 2x floor during rollout).
	rs2 := e.replicaSet(d, 2)
	e.pod(rs2, "web-b0", nil)
	e.pod(rs2, "web-b1", nil)
	for _, n := range []string{"web-b0", "web-b1"} {
		if p := e.released(n, 15*time.Second); capacity(p) != policy.CapacityOnDemand {
			t.Fatalf("rollout pod %s: capacity %q, want on-demand", n, capacity(p))
		}
	}
}

// checkReleasedAs checks a released Pod's capacity label and, for On-Demand
// and spot-preferred, the affinity and deletion cost that go with it.
func checkReleasedAs(t *testing.T, p *corev1.Pod, want policy.Capacity) {
	t.Helper()
	if got := capacity(p); got != want {
		t.Fatalf("pod %s: capacity %q, want %q", p.Name, got, want)
	}
	switch want {
	case policy.CapacityOnDemand:
		terms := requiredTerms(p)
		if len(terms) != 2 || terms[0].MatchExpressions[0].Key != "karpenter.sh/capacity-type" || terms[1].MatchExpressions[0].Values[0] != "ON_DEMAND" {
			t.Fatalf("pod %s: unexpected required terms %+v", p.Name, terms)
		}
		if p.Annotations[policy.DeletionCostAnnotation] != "100" {
			t.Fatalf("pod %s: deletion cost %q", p.Name, p.Annotations[policy.DeletionCostAnnotation])
		}
	case policy.CapacitySpot:
		if len(requiredTerms(p)) != 0 || len(preferredTerms(p)) != 2 || preferredTerms(p)[0].Weight != 100 {
			t.Fatalf("pod %s: unexpected affinity %+v", p.Name, p.Spec.Affinity)
		}
	}
}

func (e *env) spotOnly(t *testing.T) {
	d := e.deployment("batch", 2, map[string]string{policy.AnnotationOnDemand: "50%", policy.AnnotationOthers: "spot-only"})
	rs := e.replicaSet(d, 1)
	e.pod(rs, "batch-0", nil)
	e.pod(rs, "batch-1", nil)
	if p := e.released("batch-0", 15*time.Second); capacity(p) != policy.CapacityOnDemand {
		t.Fatalf("batch-0: %q", capacity(p))
	}
	p := e.released("batch-1", 15*time.Second)
	terms := requiredTerms(p)
	if capacity(p) != policy.CapacitySpot || len(terms) != 2 || terms[0].MatchExpressions[0].Values[0] != "spot" || terms[1].MatchExpressions[0].Values[0] != "SPOT" {
		t.Fatalf("batch-1: capacity %q terms %+v", capacity(p), terms)
	}
}

func (e *env) requiredAffinityTightened(t *testing.T) {
	d := e.deployment("arm", 1, map[string]string{policy.AnnotationOnDemand: "1"})
	rs := e.replicaSet(d, 1)
	e.pod(rs, "arm-0", func(p *corev1.Pod) {
		p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "kubernetes.io/arch", Operator: corev1.NodeSelectorOpIn, Values: []string{"arm64"}}}}},
		}}}
	})
	p := e.released("arm-0", 15*time.Second)
	terms := requiredTerms(p)
	if capacity(p) != policy.CapacityOnDemand || len(terms) != 1 || len(terms[0].MatchExpressions) != 2 || terms[0].MatchExpressions[1].Key != "eks.amazonaws.com/capacityType" {
		t.Fatalf("arm-0: capacity %q terms %+v", capacity(p), terms)
	}
}

func (e *env) invalidAnnotation(t *testing.T) {
	d := e.deployment("typo", 1, map[string]string{policy.AnnotationOnDemand: "two"})
	rs := e.replicaSet(d, 1)
	e.pod(rs, "typo-0", nil)
	if p := e.released("typo-0", 15*time.Second); capacity(p) != policy.CapacityNone || p.Spec.Affinity != nil {
		t.Fatalf("typo-0: capacity %q affinity %+v", capacity(p), p.Spec.Affinity)
	}
}

func (e *env) safetyValve(t *testing.T) {
	// A ReplicaSet without a Deployment: the webhook gates its Pods (it
	// only sees the owner kind) and the gate reconciler must release them.
	orphan := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "orphan", Namespace: ns},
		Spec: appsv1.ReplicaSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "orphan"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "orphan"}, Annotations: map[string]string{policy.AnnotationOnDemand: "1"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}}},
			},
		},
	}
	if err := e.c.Create(context.Background(), orphan); err != nil {
		t.Fatal(err)
	}
	if p := e.pod(orphan, "orphan-0", nil); !controller.HasGate(p) {
		t.Fatal("orphan-0 not gated")
	}
	if p := e.released("orphan-0", timeout+10*time.Second); capacity(p) != policy.CapacityNone {
		t.Fatalf("orphan-0: capacity %q", capacity(p))
	}
}

func (e *env) cacheTrimmed(t *testing.T) {
	var d appsv1.Deployment
	if err := e.cached.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "batch"}, &d); err != nil {
		t.Fatal(err)
	}
	ann := d.Spec.Template.Annotations
	if len(d.Spec.Template.Spec.Containers) != 0 || d.Spec.Selector != nil || len(d.ManagedFields) != 0 ||
		len(ann) != 2 || ann[policy.AnnotationOthers] != "spot-only" || d.UID == "" || *d.Spec.Replicas != 2 {
		t.Fatalf("cached Deployment not trimmed as expected: %+v", d)
	}
	var rs appsv1.ReplicaSet
	if err := e.cached.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "batch-r1"}, &rs); err != nil {
		t.Fatal(err)
	}
	if len(rs.Spec.Template.Spec.Containers) != 0 || rs.Annotations[policy.RevisionAnnotation] != "1" || metav1.GetControllerOf(&rs) == nil {
		t.Fatalf("cached ReplicaSet not trimmed as expected: %+v", rs)
	}
}

func (e *env) statefulSetNotGated(t *testing.T) {
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: ns},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db"}, Annotations: map[string]string{policy.AnnotationOnDemand: "1"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.invalid/app:1"}}},
			},
		},
	}
	if err := e.c.Create(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	if p := e.pod(sts, "db-0", nil); controller.HasGate(p) || p.Labels[policy.LabelCapacity] != "" {
		t.Fatalf("db-0 was gated: %+v", p.Spec.SchedulingGates)
	}
}
