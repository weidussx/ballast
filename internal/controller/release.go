// Package controller holds Ballast's reconcilers. They run only on the
// leader replica.
package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weidussx/ballast/internal/metrics"
	"github.com/weidussx/ballast/internal/policy"
)

// Event reasons.
const (
	EventReleased          = "Released"
	EventGateSlow          = "GateSlow"
	EventGateTimeout       = "GateTimeout"
	EventFloorDeficit      = "FloorDeficit"
	EventInvalidAnnotation = "InvalidAnnotation"
)

// Releaser removes Ballast's gate and writes the capacity decision.
type Releaser struct {
	Client   client.Client
	Recorder events.EventRecorder
	// Fallback is the provisioner label used when a Pod already has required
	// node affinity (see policy.ApplyConstraint).
	Fallback     policy.Provisioner
	DeletionCost int32
	Now          func() time.Time
}

// HasGate reports whether pod still carries Ballast's scheduling gate.
func HasGate(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool { return g.Name == policy.SchedulingGate })
}

// Release removes the gate and writes the decision's constraint, label and,
// for On-Demand, the deletion cost, in one JSON merge patch carrying the
// Pod's resourceVersion. A concurrent change makes the patch fail with a
// Conflict; the caller requeues and decides again from fresh state.
// The envtest in internal/apisemantics proves the API server accepts this.
func (r *Releaser) Release(ctx context.Context, pod *corev1.Pod, d policy.Decision, reason, note string) error {
	if !HasGate(pod) {
		return nil
	}
	updated := pod.DeepCopy()
	updated.Spec.SchedulingGates = slices.DeleteFunc(updated.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool { return g.Name == policy.SchedulingGate })
	policy.ApplyConstraint(&updated.Spec, d, r.Fallback)
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	updated.Labels[policy.LabelCapacity] = string(d.Capacity)
	if d.Capacity == policy.CapacityOnDemand && r.DeletionCost != 0 {
		if updated.Annotations == nil {
			updated.Annotations = map[string]string{}
		}
		updated.Annotations[policy.DeletionCostAnnotation] = strconv.Itoa(int(r.DeletionCost))
	}
	if err := r.Client.Patch(ctx, updated, client.MergeFromWithOptions(pod, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("release pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	*pod = *updated

	metrics.PodsReleased.WithLabelValues(pod.Namespace, string(d.Capacity), reason).Inc()
	metrics.GateWait.Observe(r.now().Sub(pod.CreationTimestamp.Time).Seconds())
	eventType := corev1.EventTypeNormal
	eventReason := EventReleased
	if reason == metrics.ReasonTimeout {
		eventType, eventReason = corev1.EventTypeWarning, EventGateTimeout
	}
	r.Recorder.Eventf(pod, nil, eventType, eventReason, "Release", "%s", note)
	return nil
}

func (r *Releaser) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// active reports whether a Pod counts toward its ReplicaSet: not being
// deleted and not finished.
func active(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}
