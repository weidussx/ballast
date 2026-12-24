package policy

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

const (
	karpenterKey = "karpenter.sh/capacity-type"
	eksKey       = "eks.amazonaws.com/capacityType"
)

func in(key, value string) corev1.NodeSelectorRequirement {
	return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{value}}
}

func TestParseProvisioner(t *testing.T) {
	for _, v := range []string{"eks", "karpenter"} {
		p, err := ParseProvisioner(v)
		if err != nil || string(p) != v {
			t.Errorf("ParseProvisioner(%q) = %q, %v", v, p, err)
		}
	}
	for _, v := range []string{"", "EKS", "Karpenter", "gke", " eks"} {
		if p, err := ParseProvisioner(v); err == nil {
			t.Errorf("ParseProvisioner(%q) = %q, want error", v, p)
		}
	}
}

func TestDecisionFor(t *testing.T) {
	cases := []struct {
		onDemand bool
		others   Others
		want     Decision
	}{
		{true, OthersSpotPreferred, Decision{Capacity: CapacityOnDemand, Required: true}},
		{true, OthersSpotOnly, Decision{Capacity: CapacityOnDemand, Required: true}},
		{false, OthersSpotPreferred, Decision{Capacity: CapacitySpot, Required: false}},
		{false, OthersSpotOnly, Decision{Capacity: CapacitySpot, Required: true}},
	}
	for _, tc := range cases {
		if got := DecisionFor(tc.onDemand, tc.others); got != tc.want {
			t.Errorf("DecisionFor(%v, %q) = %+v, want %+v", tc.onDemand, tc.others, got, tc.want)
		}
	}
}

func TestApplyConstraintRequiredNoAffinity(t *testing.T) {
	cases := []struct {
		name      string
		capacity  Capacity
		karpenter string
		eks       string
	}{
		{"on-demand", CapacityOnDemand, "on-demand", "ON_DEMAND"},
		{"spot-only", CapacitySpot, "spot", "SPOT"},
	}
	for _, tc := range cases {
		for _, fallback := range []Provisioner{ProvisionerEKS, ProvisionerKarpenter} {
			t.Run(tc.name+"/"+string(fallback), func(t *testing.T) {
				var spec corev1.PodSpec
				ApplyConstraint(&spec, Decision{Capacity: tc.capacity, Required: true}, fallback)
				want := &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{MatchExpressions: []corev1.NodeSelectorRequirement{in(karpenterKey, tc.karpenter)}},
					{MatchExpressions: []corev1.NodeSelectorRequirement{in(eksKey, tc.eks)}},
				}}
				got := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
				if !reflect.DeepEqual(got, want) {
					t.Errorf("required = %+v, want %+v", got, want)
				}
				if p := spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution; len(p) != 0 {
					t.Errorf("preferred = %+v, want none", p)
				}
			})
		}
	}
}

func TestApplyConstraintRequiredEmptyTermList(t *testing.T) {
	// A non-nil selector with no terms is treated like no required affinity.
	spec := corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{},
	}}}
	ApplyConstraint(&spec, Decision{Capacity: CapacityOnDemand, Required: true}, ProvisionerEKS)
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 2 {
		t.Fatalf("terms = %+v, want two OR'd terms", terms)
	}
}

func TestApplyConstraintRequiredExistingTerms(t *testing.T) {
	cases := []struct {
		fallback Provisioner
		capacity Capacity
		want     corev1.NodeSelectorRequirement
	}{
		{ProvisionerEKS, CapacityOnDemand, in(eksKey, "ON_DEMAND")},
		{ProvisionerEKS, CapacitySpot, in(eksKey, "SPOT")},
		{ProvisionerKarpenter, CapacityOnDemand, in(karpenterKey, "on-demand")},
		{ProvisionerKarpenter, CapacitySpot, in(karpenterKey, "spot")},
	}
	for _, tc := range cases {
		t.Run(string(tc.fallback)+"/"+string(tc.capacity), func(t *testing.T) {
			zone := corev1.NodeSelectorRequirement{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}
			arch := corev1.NodeSelectorRequirement{Key: "kubernetes.io/arch", Operator: corev1.NodeSelectorOpIn, Values: []string{"arm64"}}
			field := corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"n1"}}
			spec := corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{MatchExpressions: []corev1.NodeSelectorRequirement{zone}},
					{MatchExpressions: []corev1.NodeSelectorRequirement{arch}, MatchFields: []corev1.NodeSelectorRequirement{field}},
				}},
			}}}
			ApplyConstraint(&spec, Decision{Capacity: tc.capacity, Required: true}, tc.fallback)
			want := []corev1.NodeSelectorTerm{
				{MatchExpressions: []corev1.NodeSelectorRequirement{zone, tc.want}},
				{MatchExpressions: []corev1.NodeSelectorRequirement{arch, tc.want}, MatchFields: []corev1.NodeSelectorRequirement{field}},
			}
			got := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			if !reflect.DeepEqual(got, want) {
				t.Errorf("terms = %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestApplyConstraintPreferredSpot(t *testing.T) {
	existing := corev1.PreferredSchedulingTerm{Weight: 5, Preference: corev1.NodeSelectorTerm{
		MatchExpressions: []corev1.NodeSelectorRequirement{in("disk", "ssd")},
	}}
	required := &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
		{MatchExpressions: []corev1.NodeSelectorRequirement{in("zone", "a")}},
	}}
	spec := corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution:  required.DeepCopy(),
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{existing},
	}}}
	ApplyConstraint(&spec, DecisionFor(false, OthersSpotPreferred), ProvisionerEKS)
	na := spec.Affinity.NodeAffinity
	want := []corev1.PreferredSchedulingTerm{
		existing,
		{Weight: 100, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{in(karpenterKey, "spot")}}},
		{Weight: 100, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{in(eksKey, "SPOT")}}},
	}
	if !reflect.DeepEqual(na.PreferredDuringSchedulingIgnoredDuringExecution, want) {
		t.Errorf("preferred = %+v\nwant %+v", na.PreferredDuringSchedulingIgnoredDuringExecution, want)
	}
	if !reflect.DeepEqual(na.RequiredDuringSchedulingIgnoredDuringExecution, required) {
		t.Errorf("preferred decision changed required terms: %+v", na.RequiredDuringSchedulingIgnoredDuringExecution)
	}
}

func TestApplyConstraintPreferredNoAffinity(t *testing.T) {
	var spec corev1.PodSpec
	ApplyConstraint(&spec, Decision{Capacity: CapacitySpot}, ProvisionerKarpenter)
	na := spec.Affinity.NodeAffinity
	if na.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		t.Errorf("required = %+v, want nil", na.RequiredDuringSchedulingIgnoredDuringExecution)
	}
	if len(na.PreferredDuringSchedulingIgnoredDuringExecution) != 2 {
		t.Fatalf("preferred = %+v, want 2 terms", na.PreferredDuringSchedulingIgnoredDuringExecution)
	}
	for _, p := range na.PreferredDuringSchedulingIgnoredDuringExecution {
		if p.Weight != SpotPreferenceWeight {
			t.Errorf("weight = %d, want %d", p.Weight, SpotPreferenceWeight)
		}
	}
}

func TestApplyConstraintNoneWritesNothing(t *testing.T) {
	var empty corev1.PodSpec
	ApplyConstraint(&empty, Decision{Capacity: CapacityNone}, ProvisionerEKS)
	if empty.Affinity != nil {
		t.Errorf("CapacityNone created affinity %+v", empty.Affinity)
	}
	// Also for the pending value and an empty capacity, and with Required set.
	for _, c := range []Capacity{CapacityNone, CapacityPending, ""} {
		var s corev1.PodSpec
		ApplyConstraint(&s, Decision{Capacity: c, Required: true}, ProvisionerEKS)
		if s.Affinity != nil {
			t.Errorf("capacity %q created affinity %+v", c, s.Affinity)
		}
	}
}

func TestApplyConstraintKeepsPodAffinity(t *testing.T) {
	pa := &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: "kubernetes.io/hostname"}}}
	paa := &corev1.PodAntiAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{Weight: 1, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "zone"}}}}
	spec := corev1.PodSpec{Affinity: &corev1.Affinity{PodAffinity: pa.DeepCopy(), PodAntiAffinity: paa.DeepCopy()}}
	ApplyConstraint(&spec, DecisionFor(true, OthersSpotPreferred), ProvisionerEKS)
	if !reflect.DeepEqual(spec.Affinity.PodAffinity, pa) {
		t.Errorf("podAffinity changed: %+v", spec.Affinity.PodAffinity)
	}
	if !reflect.DeepEqual(spec.Affinity.PodAntiAffinity, paa) {
		t.Errorf("podAntiAffinity changed: %+v", spec.Affinity.PodAntiAffinity)
	}
	if spec.Affinity.NodeAffinity == nil || len(spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) != 2 {
		t.Errorf("node affinity not written: %+v", spec.Affinity.NodeAffinity)
	}
}
