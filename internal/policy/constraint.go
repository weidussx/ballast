package policy

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
)

// Provisioner identifies a node label convention for capacity type.
type Provisioner string

// Supported provisioners.
const (
	ProvisionerKarpenter Provisioner = "karpenter"
	ProvisionerEKS       Provisioner = "eks"
)

// ParseProvisioner validates a --existing-affinity-provisioner value.
func ParseProvisioner(v string) (Provisioner, error) {
	switch Provisioner(v) {
	case ProvisionerKarpenter, ProvisionerEKS:
		return Provisioner(v), nil
	default:
		return "", fmt.Errorf("provisioner %q is not %q or %q", v, ProvisionerEKS, ProvisionerKarpenter)
	}
}

type labelSpec struct {
	key      string
	onDemand string
	spot     string
}

var labels = map[Provisioner]labelSpec{
	ProvisionerKarpenter: {key: "karpenter.sh/capacity-type", onDemand: "on-demand", spot: "spot"},
	ProvisionerEKS:       {key: "eks.amazonaws.com/capacityType", onDemand: "ON_DEMAND", spot: "SPOT"},
}

// orderedProvisioners fixes the term order so patches are deterministic.
var orderedProvisioners = []Provisioner{ProvisionerKarpenter, ProvisionerEKS}

func requirement(p Provisioner, c Capacity) corev1.NodeSelectorRequirement {
	l := labels[p]
	v := l.spot
	if c == CapacityOnDemand {
		v = l.onDemand
	}
	return corev1.NodeSelectorRequirement{Key: l.key, Operator: corev1.NodeSelectorOpIn, Values: []string{v}}
}

// Decision is what the controller writes on a Pod when it releases it.
type Decision struct {
	Capacity Capacity // label value
	Required bool     // required (hard) vs preferred (soft) affinity
}

// DecisionFor returns the decision for a floor Pod (onDemand) or an extra Pod.
func DecisionFor(onDemand bool, others Others) Decision {
	if onDemand {
		return Decision{Capacity: CapacityOnDemand, Required: true}
	}
	return Decision{Capacity: CapacitySpot, Required: others == OthersSpotOnly}
}

// SpotPreferenceWeight is the weight of the preferred Spot terms.
const SpotPreferenceWeight = 100

// ApplyConstraint writes the decision's node affinity into spec in place.
// fallback is used only when spec already has required node-affinity terms:
// the API server forbids adding terms to a gated Pod's non-empty list, so
// the OR of both provisioners is impossible and one expression is appended
// to every existing term instead. CapacityNone writes nothing.
func ApplyConstraint(spec *corev1.PodSpec, d Decision, fallback Provisioner) {
	if d.Capacity != CapacityOnDemand && d.Capacity != CapacitySpot {
		return
	}
	if spec.Affinity == nil {
		spec.Affinity = &corev1.Affinity{}
	}
	if spec.Affinity.NodeAffinity == nil {
		spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := spec.Affinity.NodeAffinity

	if !d.Required {
		for _, p := range orderedProvisioners {
			na.PreferredDuringSchedulingIgnoredDuringExecution = append(na.PreferredDuringSchedulingIgnoredDuringExecution,
				corev1.PreferredSchedulingTerm{
					Weight:     SpotPreferenceWeight,
					Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{requirement(p, d.Capacity)}},
				})
		}
		return
	}

	req := na.RequiredDuringSchedulingIgnoredDuringExecution
	if req == nil || len(req.NodeSelectorTerms) == 0 {
		terms := make([]corev1.NodeSelectorTerm, 0, len(orderedProvisioners))
		for _, p := range orderedProvisioners {
			terms = append(terms, corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{requirement(p, d.Capacity)}})
		}
		na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: terms}
		return
	}
	r := requirement(fallback, d.Capacity)
	for i := range req.NodeSelectorTerms {
		req.NodeSelectorTerms[i].MatchExpressions = append(req.NodeSelectorTerms[i].MatchExpressions, r)
	}
}
