// Package policy holds Ballast's pure decision logic: annotation parsing,
// floor arithmetic and the node-affinity constraints written on release.
// Nothing here talks to the API server, so every rule is unit-tested.
package policy

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// Prefix is the domain used for Ballast's annotations, label and gate.
	Prefix = "ballast.io"

	// AnnotationOnDemand opts a workload in and sets the floor: "2" or "30%".
	AnnotationOnDemand = Prefix + "/on-demand"
	// AnnotationOthers chooses what happens to Pods above the floor.
	AnnotationOthers = Prefix + "/others"

	// SchedulingGate is added by the webhook and removed by the controller.
	SchedulingGate = Prefix + "/capacity"
	// LabelCapacity records Ballast's decision on the Pod.
	LabelCapacity = Prefix + "/capacity"

	// DeletionCostAnnotation is read by the ReplicaSet controller on scale-down.
	DeletionCostAnnotation = "controller.kubernetes.io/pod-deletion-cost"

	// RevisionAnnotation is set by the Deployment controller on ReplicaSets.
	RevisionAnnotation = "deployment.kubernetes.io/revision"
)

// Capacity is the value of LabelCapacity.
type Capacity string

// Values of LabelCapacity.
const (
	CapacityPending  Capacity = "pending"
	CapacityOnDemand Capacity = "on-demand"
	CapacitySpot     Capacity = "spot"
	CapacityNone     Capacity = "none"
)

// Others is the value of AnnotationOthers.
type Others string

// Values of AnnotationOthers.
const (
	OthersSpotPreferred Others = "spot-preferred"
	OthersSpotOnly      Others = "spot-only"
)

// DefaultOthers applies when AnnotationOthers is absent or empty.
const DefaultOthers = OthersSpotPreferred

// MaxAnnotationValue is the longest annotation value Ballast accepts, in
// bytes. Every valid value is far shorter; anything longer is rejected, so
// the cache may drop the rest of it (see controller.TransformDeployment).
const MaxAnnotationValue = 256

// MaxQuotedValue is how many bytes of a user-supplied value Ballast quotes
// in an error, Event note or log line, so a hostile annotation can't push an
// Event past the API server's 1 KiB note limit.
const MaxQuotedValue = 64

// Truncate shortens v to at most MaxQuotedValue bytes, cut on a UTF-8
// boundary, and marks the cut with "…". Shorter values are returned as is.
func Truncate(v string) string {
	if len(v) <= MaxQuotedValue {
		return v
	}
	cut := MaxQuotedValue
	for i := 1; i < utf8.UTFMax && cut > 0 && !utf8.RuneStart(v[cut]); i++ {
		cut--
	}
	return v[:cut] + "…"
}

// Floor is a parsed AnnotationOnDemand value.
type Floor struct {
	count   int32 // absolute count, when percent is false
	percent int32 // 0..100, when isPct is true
	isPct   bool
}

// String is the canonical form ("2" or "30%"), never the raw annotation, so
// it stays short whatever the user wrote.
func (f Floor) String() string {
	if f.isPct {
		return strconv.Itoa(int(f.percent)) + "%"
	}
	return strconv.Itoa(int(f.count))
}

// ParseFloor parses "N" (non-negative integer) or "P%" (0..100).
func ParseFloor(v string) (Floor, error) {
	s := strings.TrimSpace(v)
	if s == "" {
		return Floor{}, fmt.Errorf("%s is empty; use a count such as \"2\" or a percentage such as \"30%%\"", AnnotationOnDemand)
	}
	if len(v) > MaxAnnotationValue {
		return Floor{}, fmt.Errorf("%s=%q: longer than %d bytes; use a count such as \"2\" or a percentage such as \"30%%\"", AnnotationOnDemand, Truncate(v), MaxAnnotationValue)
	}
	if strings.ContainsAny(s, "+") {
		return Floor{}, fmt.Errorf("%s=%q: use a plain number such as \"2\" or \"30%%\"", AnnotationOnDemand, Truncate(v))
	}
	if p, ok := strings.CutSuffix(s, "%"); ok {
		n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 32)
		if err != nil || n < 0 || n > 100 {
			return Floor{}, fmt.Errorf("%s=%q: percentage must be a whole number from 0%% to 100%%", AnnotationOnDemand, Truncate(v))
		}
		return Floor{percent: int32(n), isPct: true}, nil
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil || n < 0 {
		return Floor{}, fmt.Errorf("%s=%q: must be a non-negative whole number such as \"2\" or a percentage such as \"30%%\"", AnnotationOnDemand, Truncate(v))
	}
	return Floor{count: int32(n)}, nil
}

// For returns the number of On-Demand Pods wanted for the given replicas.
// A percentage is of replicas, rounded up; an absolute count is capped at
// replicas. Negative replicas count as zero.
func (f Floor) For(replicas int32) int32 {
	if replicas <= 0 {
		return 0
	}
	if f.isPct {
		return int32(math.Ceil(float64(replicas) * float64(f.percent) / 100))
	}
	return min(f.count, replicas)
}

// ParseOthers parses AnnotationOthers. An empty value is the default. On an
// unknown value it returns the default together with an error, so callers
// can warn and carry on.
func ParseOthers(v string) (Others, error) {
	switch Others(strings.TrimSpace(v)) {
	case "":
		return DefaultOthers, nil
	case OthersSpotPreferred:
		return OthersSpotPreferred, nil
	case OthersSpotOnly:
		return OthersSpotOnly, nil
	default:
		return DefaultOthers, fmt.Errorf("%s=%q is not %q or %q; using %q", AnnotationOthers, Truncate(v), OthersSpotPreferred, OthersSpotOnly, DefaultOthers)
	}
}
