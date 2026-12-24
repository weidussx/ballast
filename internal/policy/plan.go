package policy

import (
	"sort"
	"strconv"
	"time"
)

// PodInfo is the subset of a Pod the planner needs.
type PodInfo struct {
	Name       string
	Created    time.Time
	Gated      bool     // carries SchedulingGate
	Capacity   Capacity // LabelCapacity value
	Active     bool     // not terminating, not Succeeded/Failed
	ReplicaSet string   // controlling ReplicaSet name
}

// Assignment is the planner's decision for one gated Pod.
type Assignment struct {
	Pod      string
	OnDemand bool
}

// Plan is the planner's output for one Deployment.
type Plan struct {
	Floor       int32        // On-Demand Pods wanted in the newest ReplicaSet
	OnDemand    int32        // active On-Demand Pods in the newest ReplicaSet after this plan
	Deficit     int32        // floor slots the newest ReplicaSet can't fill with existing Pods
	Assignments []Assignment // gated Pods to release, oldest first
}

// Decide applies the Deployment rule. newestSize is the newest
// ReplicaSet's own Pod count (status.replicas): it includes Pods Ballast
// never labelled (created before opt-in or while the webhook failed open),
// which the label-filtered Pod cache can't see, so the deficit counts them. Gated Pods of the newest ReplicaSet,
// oldest first, fill the floor that its already-released On-Demand Pods
// leave open; every other gated Pod (rest of the newest ReplicaSet and all
// Pods of older ReplicaSets) is an "others" Pod. The newest ReplicaSet never
// counts On-Demand Pods of older ReplicaSets, so a rollout can briefly run
// up to twice the floor on On-Demand.
func Decide(floor int32, newestRS string, newestSize int32, pods []PodInfo) Plan {
	c := countActive(newestRS, pods)
	onDemand := c.onDemand

	plan := Plan{Floor: floor}
	open := max(floor-onDemand, 0)
	for _, p := range c.newestGated {
		take := open > 0
		if take {
			open--
			onDemand++
		}
		plan.Assignments = append(plan.Assignments, Assignment{Pod: p.Name, OnDemand: take})
	}
	for _, p := range c.olderGated {
		plan.Assignments = append(plan.Assignments, Assignment{Pod: p.Name})
	}
	plan.OnDemand = onDemand
	plan.Deficit = max(min(floor, max(c.newestActive, newestSize))-onDemand, 0)
	return plan
}

// census is what Decide counts over the active Pods.
type census struct {
	newestActive int32     // active Pods of the newest ReplicaSet
	onDemand     int32     // released On-Demand Pods of the newest ReplicaSet
	newestGated  []PodInfo // gated Pods of the newest ReplicaSet, oldest first
	olderGated   []PodInfo // gated Pods of every other ReplicaSet, oldest first
}

// countActive sorts the active Pods into a census; inactive Pods count for
// nothing.
func countActive(newestRS string, pods []PodInfo) census {
	var c census
	for _, p := range pods {
		if !p.Active {
			continue
		}
		if p.ReplicaSet == newestRS {
			c.newestActive++
			if !p.Gated && p.Capacity == CapacityOnDemand {
				c.onDemand++
			}
		}
		if !p.Gated {
			continue
		}
		if p.ReplicaSet == newestRS {
			c.newestGated = append(c.newestGated, p)
		} else {
			c.olderGated = append(c.olderGated, p)
		}
	}
	sortOldestFirst(c.newestGated)
	sortOldestFirst(c.olderGated)
	return c
}

func sortOldestFirst(pods []PodInfo) {
	sort.SliceStable(pods, func(i, j int) bool {
		if !pods[i].Created.Equal(pods[j].Created) {
			return pods[i].Created.Before(pods[j].Created)
		}
		return pods[i].Name < pods[j].Name
	})
}

// Revision parses a ReplicaSet's deployment.kubernetes.io/revision value;
// a missing or malformed value counts as revision 0.
func Revision(v string) int64 {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
