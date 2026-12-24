// Package webhook holds the Pod mutating webhook. It only adds Ballast's
// scheduling gate (and the pending label) to candidate Pods at CREATE; every
// placement decision is the controller's.
package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/weidussx/ballast/internal/metrics"
	"github.com/weidussx/ballast/internal/policy"
)

// Path is where the handler is served.
const Path = "/mutate-pods"

// LeaderChecker reports whether a controller replica holds a fresh Lease.
type LeaderChecker interface {
	Fresh(ctx context.Context) (bool, error)
}

// PodGater adds the scheduling gate to opted-in Pods owned by a ReplicaSet.
type PodGater struct {
	Decoder admission.Decoder
	Leader  LeaderChecker
}

// Candidate reports whether Ballast gates this Pod: it carries the on-demand
// annotation and its controller is a ReplicaSet. StatefulSet, Job, DaemonSet
// and bare Pods are never gated in v1, even with the annotation.
func Candidate(pod *corev1.Pod) bool {
	if _, ok := pod.Annotations[policy.AnnotationOnDemand]; !ok {
		return false
	}
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.Kind == "ReplicaSet" && owner.APIVersion == "apps/v1"
}

// Handle implements admission.Handler. Errors never block the Pod: the
// webhook admits it unchanged, the same outcome as failurePolicy: Ignore.
func (g *PodGater) Handle(ctx context.Context, req admission.Request) admission.Response {
	log := logf.FromContext(ctx).WithValues("namespace", req.Namespace, "generateName", req.Name)
	if req.Operation != admissionv1.Create {
		metrics.WebhookRequests.WithLabelValues(metrics.WebhookSkipped).Inc()
		return admission.Allowed("not a CREATE")
	}
	var pod corev1.Pod
	if err := g.Decoder.Decode(req, &pod); err != nil {
		metrics.WebhookRequests.WithLabelValues(metrics.WebhookError).Inc()
		log.Error(err, "decode Pod; admitting unchanged")
		return admission.Allowed("undecodable Pod admitted unchanged")
	}
	if !Candidate(&pod) {
		metrics.WebhookRequests.WithLabelValues(metrics.WebhookSkipped).Inc()
		return admission.Allowed("not a Ballast candidate")
	}
	fresh, err := g.Leader.Fresh(ctx)
	if err != nil || !fresh {
		metrics.WebhookRequests.WithLabelValues(metrics.WebhookStaleLeader).Inc()
		log.Info("no fresh controller lease; admitting without gate (fail open)", "error", err)
		return admission.Allowed("no Ballast controller leading; Pod not gated")
	}

	orig, err := json.Marshal(&pod)
	if err != nil {
		metrics.WebhookRequests.WithLabelValues(metrics.WebhookError).Inc()
		return admission.Allowed("marshal failed; Pod admitted unchanged")
	}
	Gate(&pod)
	mutated, err := json.Marshal(&pod)
	if err != nil {
		metrics.WebhookRequests.WithLabelValues(metrics.WebhookError).Inc()
		return admission.Allowed("marshal failed; Pod admitted unchanged")
	}
	metrics.WebhookRequests.WithLabelValues(metrics.WebhookGated).Inc()
	resp := admission.PatchResponseFromRaw(orig, mutated)
	if resp.Result == nil || resp.Result.Code == 0 {
		resp.Result = &metav1.Status{Code: http.StatusOK}
	}
	return resp
}

// Gate adds Ballast's scheduling gate and pending label. It is idempotent.
func Gate(pod *corev1.Pod) {
	if !slices.ContainsFunc(pod.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool { return g.Name == policy.SchedulingGate }) {
		pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: policy.SchedulingGate})
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[policy.LabelCapacity] = string(policy.CapacityPending)
}
