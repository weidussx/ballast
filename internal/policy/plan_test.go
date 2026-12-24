package policy

import (
	"reflect"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func at(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }

func gated(name, rs string, sec int) PodInfo {
	return PodInfo{Name: name, Created: at(sec), Gated: true, Capacity: CapacityPending, Active: true, ReplicaSet: rs}
}

func released(name, rs string, sec int, c Capacity) PodInfo {
	return PodInfo{Name: name, Created: at(sec), Capacity: c, Active: true, ReplicaSet: rs}
}

func onDemandNames(p Plan) []string {
	var out []string
	for _, a := range p.Assignments {
		if a.OnDemand {
			out = append(out, a.Pod)
		}
	}
	return out
}

func order(p Plan) []string {
	var out []string
	for _, a := range p.Assignments {
		out = append(out, a.Pod)
	}
	return out
}

func TestDecideFillsFloorOldestFirstWithNameTiebreak(t *testing.T) {
	pods := []PodInfo{
		gated("d", "rs2", 3),
		gated("c", "rs2", 1),
		gated("b", "rs2", 1),
		gated("a", "rs2", 2),
	}
	p := Decide(2, "rs2", 0, pods)
	if got, want := order(p), []string{"b", "c", "a", "d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if got, want := onDemandNames(p), []string{"b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("on-demand = %v, want %v", got, want)
	}
	if p.Floor != 2 || p.OnDemand != 2 || p.Deficit != 0 {
		t.Errorf("plan = %+v", p)
	}
}

func TestDecideCountsAlreadyReleasedOnDemand(t *testing.T) {
	pods := []PodInfo{
		released("x", "rs2", 0, CapacityOnDemand),
		released("y", "rs2", 0, CapacitySpot),
		gated("a", "rs2", 1),
		gated("b", "rs2", 2),
	}
	p := Decide(2, "rs2", 0, pods)
	if got, want := onDemandNames(p), []string{"a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("on-demand = %v, want %v", got, want)
	}
	if p.OnDemand != 2 || p.Deficit != 0 {
		t.Errorf("plan = %+v", p)
	}
	if len(p.Assignments) != 2 {
		t.Errorf("released Pods must not be reassigned: %+v", p.Assignments)
	}
}

func TestDecideFloorAlreadyMet(t *testing.T) {
	pods := []PodInfo{
		released("x", "rs1", 0, CapacityOnDemand),
		released("y", "rs1", 0, CapacityOnDemand),
		released("z", "rs1", 0, CapacityOnDemand), // above floor (e.g. floor was lowered)
		gated("a", "rs1", 1),
	}
	p := Decide(2, "rs1", 0, pods)
	if len(onDemandNames(p)) != 0 {
		t.Errorf("on-demand = %v, want none", onDemandNames(p))
	}
	if p.OnDemand != 3 || p.Deficit != 0 {
		t.Errorf("plan = %+v", p)
	}
}

func TestDecideOlderReplicaSetGatedAreAlwaysOthers(t *testing.T) {
	pods := []PodInfo{
		gated("old-a", "rs1", 0), // older than every newest-RS Pod
		gated("old-b", "rs1", 0),
		gated("new-a", "rs2", 5),
	}
	p := Decide(3, "rs2", 0, pods)
	want := []Assignment{{Pod: "new-a", OnDemand: true}, {Pod: "old-a"}, {Pod: "old-b"}}
	if !reflect.DeepEqual(p.Assignments, want) {
		t.Errorf("assignments = %+v, want %+v", p.Assignments, want)
	}
	// Floor 3, only one newest-RS Pod: fewer Pods than floor is not a deficit.
	if p.OnDemand != 1 || p.Deficit != 0 {
		t.Errorf("plan = %+v", p)
	}
}

func TestDecideRolloutAllowsUpToTwiceFloor(t *testing.T) {
	// replicas 4, floor 2. Old RS fully released with 2 on-demand. The new RS
	// gets 2 surge Pods; both become on-demand although rs1 already has 2.
	pods := []PodInfo{
		released("old-1", "rs1", 0, CapacityOnDemand),
		released("old-2", "rs1", 0, CapacityOnDemand),
		released("old-3", "rs1", 0, CapacitySpot),
		released("old-4", "rs1", 0, CapacitySpot),
		gated("new-1", "rs2", 10),
		gated("new-2", "rs2", 11),
	}
	floor := mustFloor(t, "50%").For(4)
	p := Decide(floor, "rs2", 0, pods)
	if got, want := onDemandNames(p), []string{"new-1", "new-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("on-demand = %v, want %v", got, want)
	}
	totalOnDemand := 2 + len(onDemandNames(p))
	if totalOnDemand != int(2*floor) {
		t.Errorf("on-demand across both ReplicaSets = %d, want %d (2x floor)", totalOnDemand, 2*floor)
	}
	if p.OnDemand != 2 {
		t.Errorf("OnDemand (newest RS only) = %d, want 2", p.OnDemand)
	}

	// Next step of the rollout: rs2 gets two more Pods; floor is met in rs2
	// so they are others.
	pods = append(pods,
		released("new-1", "rs2", 10, CapacityOnDemand),
		released("new-2", "rs2", 11, CapacityOnDemand),
		gated("new-3", "rs2", 20),
		gated("new-4", "rs2", 21),
	)
	pods = append(pods[:4], pods[6:]...)
	p = Decide(floor, "rs2", 0, pods)
	if len(onDemandNames(p)) != 0 || len(p.Assignments) != 2 {
		t.Errorf("second step assignments = %+v, want two others", p.Assignments)
	}
}

func TestDecideIgnoresInactivePods(t *testing.T) {
	gone := released("gone", "rs1", 0, CapacityOnDemand)
	gone.Active = false
	gonegated := gated("gone-gated", "rs1", 0)
	gonegated.Active = false
	pods := []PodInfo{gone, gonegated, gated("a", "rs1", 1)}
	p := Decide(1, "rs1", 0, pods)
	want := []Assignment{{Pod: "a", OnDemand: true}}
	if !reflect.DeepEqual(p.Assignments, want) {
		t.Errorf("assignments = %+v, want %+v", p.Assignments, want)
	}
	if p.OnDemand != 1 || p.Deficit != 0 {
		t.Errorf("plan = %+v", p)
	}
}

func TestDecideDeficit(t *testing.T) {
	cases := []struct {
		name        string
		floor       int32
		pods        []PodInfo
		wantDeficit int32
		wantOD      int32
	}{
		{
			name:  "ungated spot Pods occupy floor slots",
			floor: 2,
			pods: []PodInfo{
				released("s1", "rs1", 0, CapacitySpot),
				released("s2", "rs1", 0, CapacityNone),
				released("s3", "rs1", 0, ""), // created before opt-in, no label
			},
			wantDeficit: 2,
		},
		{
			name:  "partly filled by a gated Pod",
			floor: 3,
			pods: []PodInfo{
				released("s1", "rs1", 0, CapacitySpot),
				released("s2", "rs1", 0, CapacitySpot),
				gated("g1", "rs1", 1),
			},
			wantDeficit: 2,
			wantOD:      1,
		},
		{
			name:  "fewer Pods than floor is no deficit",
			floor: 5,
			pods: []PodInfo{
				gated("g1", "rs1", 1),
				gated("g2", "rs1", 2),
			},
			wantOD: 2,
		},
		{
			name:  "older-RS on-demand does not fill the newest RS floor",
			floor: 1,
			pods: []PodInfo{
				released("o1", "rs0", 0, CapacityOnDemand),
				released("s1", "rs1", 0, CapacitySpot),
			},
			wantDeficit: 1,
		},
		{
			name:  "inactive Pods don't count toward live Pods",
			floor: 2,
			pods: func() []PodInfo {
				p := released("s1", "rs1", 0, CapacitySpot)
				p.Active = false
				return []PodInfo{p}
			}(),
		},
		{
			name:  "floor zero",
			floor: 0,
			pods:  []PodInfo{released("s1", "rs1", 0, CapacitySpot), gated("g", "rs1", 1)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Decide(tc.floor, "rs1", 0, tc.pods)
			if p.Deficit != tc.wantDeficit || p.OnDemand != tc.wantOD {
				t.Errorf("deficit=%d onDemand=%d, want deficit=%d onDemand=%d (plan %+v)", p.Deficit, p.OnDemand, tc.wantDeficit, tc.wantOD, p)
			}
		})
	}
}

func TestDecideEmpty(t *testing.T) {
	p := Decide(2, "", 0, nil)
	if len(p.Assignments) != 0 || p.Deficit != 0 || p.OnDemand != 0 || p.Floor != 2 {
		t.Errorf("plan = %+v", p)
	}
}

func TestDecideDoesNotReorderInput(t *testing.T) {
	pods := []PodInfo{gated("b", "rs1", 2), gated("a", "rs1", 1)}
	Decide(1, "rs1", 0, pods)
	if pods[0].Name != "b" || pods[1].Name != "a" {
		t.Errorf("Decide reordered its input: %+v", pods)
	}
}

func TestRevision(t *testing.T) {
	cases := map[string]int64{
		"":                     0,
		"1":                    1,
		"42":                   42,
		"abc":                  0,
		"-3":                   -3,
		"1.5":                  0,
		"9223372036854775807":  9223372036854775807,
		"92233720368547758070": 0,
	}
	for in, want := range cases {
		if got := Revision(in); got != want {
			t.Errorf("Revision(%q) = %d, want %d", in, got, want)
		}
	}
}
