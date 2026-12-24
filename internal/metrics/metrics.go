// Package metrics defines Ballast's Prometheus metrics, registered on the
// controller-runtime registry so they are served on the manager's /metrics.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Release reasons (label "reason" on PodsReleased).
const (
	ReasonFloor             = "floor"
	ReasonOthers            = "others"
	ReasonTimeout           = "timeout"
	ReasonInvalidAnnotation = "invalid-annotation"
	ReasonOptedOut          = "opted-out"
	ReasonUnsupportedOwner  = "unsupported-owner"
)

// Webhook results (label "result" on WebhookRequests).
const (
	WebhookGated       = "gated"
	WebhookSkipped     = "skipped"
	WebhookStaleLeader = "stale-leader"
	WebhookError       = "error"
)

var (
	FloorTarget = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ballast_floor_target",
		Help: "On-Demand Pods wanted in the newest ReplicaSet of a Deployment.",
	}, []string{"namespace", "deployment"})

	FloorOnDemand = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ballast_floor_on_demand_pods",
		Help: "Active Pods released to On-Demand in the newest ReplicaSet of a Deployment.",
	}, []string{"namespace", "deployment"})

	FloorDeficit = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ballast_floor_deficit",
		Help: "Floor slots the newest ReplicaSet can't fill with its existing Pods. Ballast does not self-heal this in v1.",
	}, []string{"namespace", "deployment"})

	PodsReleased = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ballast_pods_released_total",
		Help: "Pods whose scheduling gate Ballast removed, by capacity decision and reason.",
	}, []string{"namespace", "capacity", "reason"})

	GateWait = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "ballast_gate_wait_seconds",
		Help:    "Time from Pod creation to Ballast removing its scheduling gate.",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 90, 120, 180},
	})

	GateSlow = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ballast_gate_slow_total",
		Help: "Pods still gated after --gate-warn-after.",
	}, []string{"namespace"})

	WebhookRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ballast_webhook_requests_total",
		Help: "Pod admission requests handled by the webhook, by result.",
	}, []string{"result"})
)

func init() {
	crmetrics.Registry.MustRegister(FloorTarget, FloorOnDemand, FloorDeficit, PodsReleased, GateWait, GateSlow, WebhookRequests)
}

// ForgetDeployment drops the per-Deployment gauges.
func ForgetDeployment(namespace, name string) {
	FloorTarget.DeleteLabelValues(namespace, name)
	FloorOnDemand.DeleteLabelValues(namespace, name)
	FloorDeficit.DeleteLabelValues(namespace, name)
}
