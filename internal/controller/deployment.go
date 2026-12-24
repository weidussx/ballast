package controller

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/weidussx/ballast/internal/metrics"
	"github.com/weidussx/ballast/internal/policy"
)

// Field indexes.
const (
	// IndexPodReplicaSet indexes Pods by the name of their controlling ReplicaSet.
	IndexPodReplicaSet = "ballast.controller.replicaset"
	// IndexReplicaSetDeployment indexes ReplicaSets by their controlling Deployment.
	IndexReplicaSetDeployment = "ballast.controller.deployment"
)

// SetupIndexes registers the field indexes the reconcilers list by.
func SetupIndexes(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &corev1.Pod{}, IndexPodReplicaSet, func(o client.Object) []string {
		if ref := metav1.GetControllerOf(o); ref != nil && ref.Kind == "ReplicaSet" {
			return []string{ref.Name}
		}
		return nil
	}); err != nil {
		return err
	}
	return mgr.GetFieldIndexer().IndexField(ctx, &appsv1.ReplicaSet{}, IndexReplicaSetDeployment, func(o client.Object) []string {
		if ref := metav1.GetControllerOf(o); ref != nil && ref.Kind == "Deployment" {
			return []string{ref.Name}
		}
		return nil
	})
}

// DefaultMaxReleasesPerPass bounds the release patches one reconcile sends
// when DeploymentReconciler.MaxReleasesPerPass is not set.
const DefaultMaxReleasesPerPass = 100

// nextBatch is the requeue delay after a reconcile stopped at
// MaxReleasesPerPass. It puts the Deployment at the back of the queue, so
// other Deployments get a worker before its next batch.
const nextBatch = time.Millisecond

// recentReleaseTTL is how long a successful Pod release is remembered so a
// stale informer cache on the next reconcile does not re-plan or over-allocate
// the floor before the watch catches up.
const recentReleaseTTL = 30 * time.Second

// DeploymentReconciler applies the floor rule to one Deployment at a time.
// controller-runtime never reconciles the same Deployment on two workers at
// once; the maps below are shared across Deployments and guarded by mu.
type DeploymentReconciler struct {
	Client   client.Client
	Recorder events.EventRecorder
	Releaser *Releaser
	// DeficitGrace is how long a deficit must last before FloorDeficit is
	// emitted, so a ReplicaSet whose new Pods aren't in the cache yet does
	// not raise a false alarm. The gauge is set at once either way.
	DeficitGrace time.Duration
	// EventEvery limits repeats of the same Deployment Warning Event.
	// Zero emits on every reconcile.
	EventEvery time.Duration
	// MaxConcurrentReconciles is the number of Deployments reconciled in
	// parallel (default 1).
	MaxConcurrentReconciles int
	// MaxReleasesPerPass bounds the Pod patches one reconcile sends; the
	// rest go out on an immediate requeue, so one huge Deployment can't hold
	// a worker for long. Zero means DefaultMaxReleasesPerPass.
	MaxReleasesPerPass int
	Now                func() time.Time

	mu           sync.Mutex
	deficitSince map[types.NamespacedName]time.Time
	// lastWarning holds one entry per Deployment and reason; forget drops
	// them, so the map is bounded by the opted-in Deployments.
	lastWarning map[warningKey]lastEvent
	// recentReleases tracks Pods this leader successfully released, keyed by
	// UID, until the informer cache reflects gate removal or the TTL expires.
	recentReleases map[types.UID]recentRelease
}

type recentRelease struct {
	capacity  policy.Capacity
	expiresAt time.Time
}

type warningKey struct {
	deployment types.NamespacedName
	reason     string
}

type lastEvent struct {
	at   time.Time
	note uint64 // FNV-1a of the note, so a different note is emitted at once
}

// warningReasons are the reasons warn is called with; forget clears them.
var warningReasons = []string{EventInvalidAnnotation, EventFloorDeficit}

func (r *DeploymentReconciler) maxReleases() int {
	if r.MaxReleasesPerPass > 0 {
		return r.MaxReleasesPerPass
	}
	return DefaultMaxReleasesPerPass
}

func (r *DeploymentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// warn emits a Warning Event on d unless the same reason and note were
// emitted for d within EventEvery. Notes must quote user input only through
// policy.Truncate (the API server rejects notes over 1 KiB).
func (r *DeploymentReconciler) warn(d *appsv1.Deployment, reason, action, note string) {
	key := warningKey{deployment: types.NamespacedName{Namespace: d.Namespace, Name: d.Name}, reason: reason}
	h := fnv.New64a()
	_, _ = h.Write([]byte(note))
	sum := h.Sum64()
	now := r.now()
	r.mu.Lock()
	if r.lastWarning == nil {
		r.lastWarning = map[warningKey]lastEvent{}
	}
	last, seen := r.lastWarning[key]
	if seen && last.note == sum && r.EventEvery > 0 && now.Sub(last.at) < r.EventEvery {
		r.mu.Unlock()
		return
	}
	r.lastWarning[key] = lastEvent{at: now, note: sum}
	r.mu.Unlock()
	r.Recorder.Eventf(d, nil, corev1.EventTypeWarning, reason, action, "%s", note)
}

// deficitAge records when a Deployment's deficit started and returns how
// long it has lasted; a zero deficit clears it.
func (r *DeploymentReconciler) deficitAge(key types.NamespacedName, deficit int32) time.Duration {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deficitSince == nil {
		r.deficitSince = map[types.NamespacedName]time.Time{}
	}
	if deficit <= 0 {
		delete(r.deficitSince, key)
		return 0
	}
	since, ok := r.deficitSince[key]
	if !ok {
		r.deficitSince[key] = now
		return 0
	}
	return now.Sub(since)
}

// forgetFloor drops the floor gauges and the deficit clock.
func (r *DeploymentReconciler) forgetFloor(key types.NamespacedName) {
	metrics.ForgetDeployment(key.Namespace, key.Name)
	r.deficitAge(key, 0)
}

// forget drops everything kept for a Deployment that was deleted or opted out.
func (r *DeploymentReconciler) forget(key types.NamespacedName) {
	r.forgetFloor(key)
	r.mu.Lock()
	for _, reason := range warningReasons {
		delete(r.lastWarning, warningKey{deployment: key, reason: reason})
	}
	r.mu.Unlock()
}

func hasOptIn(o client.Object) bool {
	d, ok := o.(*appsv1.Deployment)
	if !ok {
		return false
	}
	_, found := d.Spec.Template.Annotations[policy.AnnotationOnDemand]
	return found
}

// optInPredicate passes Deployments that are, or just stopped being, opted in.
var optInPredicate = predicate.Funcs{
	CreateFunc:  func(e event.CreateEvent) bool { return hasOptIn(e.Object) },
	DeleteFunc:  func(e event.DeleteEvent) bool { return hasOptIn(e.Object) },
	UpdateFunc:  func(e event.UpdateEvent) bool { return hasOptIn(e.ObjectOld) || hasOptIn(e.ObjectNew) },
	GenericFunc: func(e event.GenericEvent) bool { return hasOptIn(e.Object) },
}

// SetupWithManager wires the watches: Deployments, their ReplicaSets, and
// Ballast-labelled Pods (mapped through their ReplicaSet).
func (r *DeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("deployment").
		For(&appsv1.Deployment{}, builder.WithPredicates(optInPredicate)).
		Watches(&appsv1.ReplicaSet{}, handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &appsv1.Deployment{}, handler.OnlyControllerOwner())).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.podToDeployment)).
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}

func (r *DeploymentReconciler) podToDeployment(ctx context.Context, o client.Object) []reconcile.Request {
	ref := metav1.GetControllerOf(o)
	if ref == nil || ref.Kind != "ReplicaSet" {
		return nil
	}
	var rs appsv1.ReplicaSet
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: o.GetNamespace(), Name: ref.Name}, &rs); err != nil {
		return nil
	}
	dref := metav1.GetControllerOf(&rs)
	if dref == nil || dref.Kind != "Deployment" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: dref.Name}}}
}

// Reconcile implements the Deployment rule (docs/behaviour.md).
func (r *DeploymentReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var d appsv1.Deployment
	if err := r.Client.Get(ctx, req.NamespacedName, &d); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(req.NamespacedName)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	rsets, pods, err := r.workload(ctx, &d)
	if err != nil {
		return reconcile.Result{}, err
	}

	raw, optedIn := d.Spec.Template.Annotations[policy.AnnotationOnDemand]
	if !optedIn {
		r.forget(req.NamespacedName)
		return r.releaseAll(ctx, pods, metrics.ReasonOptedOut,
			fmt.Sprintf("Deployment %s no longer has %s; released with no capacity constraint", d.Name, policy.AnnotationOnDemand))
	}
	floor, err := policy.ParseFloor(raw)
	if err != nil {
		// Keep the InvalidAnnotation entry, or the warning would repeat on
		// every reconcile.
		r.forgetFloor(req.NamespacedName)
		r.warn(&d, EventInvalidAnnotation, "Validate", err.Error()+"; gated Pods are released with no capacity constraint")
		return r.releaseAll(ctx, pods, metrics.ReasonInvalidAnnotation,
			fmt.Sprintf("invalid %s on Deployment %s; released with no capacity constraint", policy.AnnotationOnDemand, d.Name))
	}
	others, err := policy.ParseOthers(d.Spec.Template.Annotations[policy.AnnotationOthers])
	if err != nil {
		r.warn(&d, EventInvalidAnnotation, "Validate", err.Error())
	}

	replicas := int32(1)
	if d.Spec.Replicas != nil {
		replicas = *d.Spec.Replicas
	}
	fs := floorSpec{floor: floor, others: others, replicas: replicas, want: floor.For(replicas), newest: newestReplicaSet(rsets)}
	infos, byName := r.podInfos(pods)
	plan := policy.Decide(fs.want, fs.newest, replicaSetSize(rsets, fs.newest), infos)

	requeue, more, err := r.releasePlan(ctx, plan.Assignments, byName, fs)
	if err != nil {
		return reconcile.Result{}, err
	}

	metrics.FloorTarget.WithLabelValues(d.Namespace, d.Name).Set(float64(plan.Floor))
	metrics.FloorOnDemand.WithLabelValues(d.Namespace, d.Name).Set(float64(plan.OnDemand))
	metrics.FloorDeficit.WithLabelValues(d.Namespace, d.Name).Set(float64(plan.Deficit))
	age := r.deficitAge(req.NamespacedName, plan.Deficit)
	if more {
		return reconcile.Result{RequeueAfter: nextBatch}, nil
	}
	if plan.Deficit > 0 && !requeue {
		if age < r.DeficitGrace {
			return reconcile.Result{RequeueAfter: r.DeficitGrace - age}, nil
		}
		r.warn(&d, EventFloorDeficit, "Reconcile", fmt.Sprintf(
			"newest ReplicaSet %s has %d On-Demand Pods, floor is %d; %d of its Pods are not on On-Demand (released by the safety valve, created before opt-in, or admitted while the webhook failed open). Ballast does not move running Pods; restart the Deployment to rebalance",
			fs.newest, plan.OnDemand, plan.Floor, plan.Deficit))
	}
	return requeueIf(requeue), nil
}

// floorSpec is the Deployment's floor as one reconcile reads it; release
// notes quote it.
type floorSpec struct {
	floor    policy.Floor
	others   policy.Others
	replicas int32  // spec.replicas
	want     int32  // floor.For(replicas)
	newest   string // newest ReplicaSet
}

// decide returns the Decision for one assignment and the reason and note
// its release is recorded with.
func (fs floorSpec) decide(a policy.Assignment) (dec policy.Decision, reason, note string) {
	dec = policy.DecisionFor(a.OnDemand, fs.others)
	if a.OnDemand {
		return dec, metrics.ReasonFloor, fmt.Sprintf("on-demand (floor %d of %d replicas from %s=%s; newest ReplicaSet %s)", fs.want, fs.replicas, policy.AnnotationOnDemand, fs.floor, fs.newest)
	}
	return dec, metrics.ReasonOthers, fmt.Sprintf("%s (others=%s; floor %d of %d replicas is %s)", dec.Capacity, fs.others, fs.want, fs.replicas, fs.floor)
}

// podInfos returns the planner's view of pods and an index by name. Every
// Pod here has a controlling ReplicaSet (workload lists them by it). Any Pod
// that still appears gated in a lagging informer cache but was recently
// released by this leader is presented as already released with its assigned
// capacity so policy.Decide does not double-allocate the floor.
func (r *DeploymentReconciler) podInfos(pods []corev1.Pod) ([]policy.PodInfo, map[string]*corev1.Pod) {
	now := r.now()
	infos := make([]policy.PodInfo, 0, len(pods))
	byName := make(map[string]*corev1.Pod, len(pods))

	r.mu.Lock()
	r.pruneRecentReleasesLocked(now)
	for i := range pods {
		p := &pods[i]
		byName[p.Name] = p
		ref := metav1.GetControllerOf(p)
		gated := HasGate(p)
		cap := policy.Capacity(p.Labels[policy.LabelCapacity])
		if !gated {
			delete(r.recentReleases, p.UID)
		} else if rel, ok := r.recentReleases[p.UID]; ok {
			gated = false
			cap = rel.capacity
		}
		infos = append(infos, policy.PodInfo{
			Name:       p.Name,
			Created:    p.CreationTimestamp.Time,
			Gated:      gated,
			Capacity:   cap,
			Active:     active(p),
			ReplicaSet: ref.Name,
		})
	}
	r.mu.Unlock()
	return infos, byName
}

func (r *DeploymentReconciler) recordRelease(uid types.UID, cap policy.Capacity) {
	if uid == "" {
		return
	}
	now := r.now()
	r.mu.Lock()
	if r.recentReleases == nil {
		r.recentReleases = map[types.UID]recentRelease{}
	}
	r.recentReleases[uid] = recentRelease{capacity: cap, expiresAt: now.Add(recentReleaseTTL)}
	r.mu.Unlock()
}

func (r *DeploymentReconciler) pruneRecentReleasesLocked(now time.Time) {
	for uid, rel := range r.recentReleases {
		if !now.Before(rel.expiresAt) {
			delete(r.recentReleases, uid)
		}
	}
}

// replicaSetSize returns status.replicas of the named ReplicaSet, 0 if absent.
func replicaSetSize(rsets []appsv1.ReplicaSet, name string) int32 {
	var size int32
	for i := range rsets {
		if rsets[i].Name == name {
			size = rsets[i].Status.Replicas
		}
	}
	return size
}

// releasePlan releases the assigned Pods in order, at most maxReleases per
// pass. more reports that assignments are left for the next batch; requeue
// that a release hit a Conflict or NotFound. A non-conflict error on one Pod
// is accumulated and returned without starving the remaining Pods in the pass.
func (r *DeploymentReconciler) releasePlan(ctx context.Context, assignments []policy.Assignment, byName map[string]*corev1.Pod, fs floorSpec) (requeue, more bool, err error) {
	log := logf.FromContext(ctx)
	var errs []error
	for i, a := range assignments {
		if i == r.maxReleases() {
			return requeue, true, errors.Join(errs...)
		}
		p := byName[a.Pod]
		dec, reason, note := fs.decide(a)
		retry, rerr := r.release(ctx, p, dec, reason, note)
		if rerr != nil {
			errs = append(errs, rerr)
			continue
		}
		if retry {
			requeue = true
			continue
		}
		log.V(1).Info("released pod", "pod", p.Name, "capacity", dec.Capacity, "required", dec.Required)
	}
	return requeue, false, errors.Join(errs...)
}

// release releases one Pod. A Conflict or NotFound is not an error: retry
// reports it, so the caller requeues and decides again from fresh state.
func (r *DeploymentReconciler) release(ctx context.Context, p *corev1.Pod, dec policy.Decision, reason, note string) (retry bool, err error) {
	err = r.Releaser.Release(ctx, p, dec, reason, note)
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return true, nil
	}
	if err == nil {
		r.recordRelease(p.UID, dec.Capacity)
	}
	return false, err
}

// requeueIf retries soon after a Conflict: the cache was stale, so the next
// pass decides again from the Pod's current state.
func requeueIf(b bool) reconcile.Result {
	if b {
		return reconcile.Result{RequeueAfter: time.Second}
	}
	return reconcile.Result{}
}

// workload returns the Deployment's ReplicaSets and their Ballast-labelled
// Pods (the Pod cache only holds Pods with policy.LabelCapacity).
func (r *DeploymentReconciler) workload(ctx context.Context, d *appsv1.Deployment) ([]appsv1.ReplicaSet, []corev1.Pod, error) {
	var rsList appsv1.ReplicaSetList
	if err := r.Client.List(ctx, &rsList, client.InNamespace(d.Namespace), client.MatchingFields{IndexReplicaSetDeployment: d.Name}); err != nil {
		return nil, nil, fmt.Errorf("list ReplicaSets of %s/%s: %w", d.Namespace, d.Name, err)
	}
	rsets := slices.DeleteFunc(rsList.Items, func(rs appsv1.ReplicaSet) bool {
		ref := metav1.GetControllerOf(&rs)
		return ref == nil || ref.UID != d.UID
	})
	var pods []corev1.Pod
	for i := range rsets {
		var pl corev1.PodList
		if err := r.Client.List(ctx, &pl, client.InNamespace(d.Namespace), client.MatchingFields{IndexPodReplicaSet: rsets[i].Name}); err != nil {
			return nil, nil, fmt.Errorf("list Pods of ReplicaSet %s/%s: %w", d.Namespace, rsets[i].Name, err)
		}
		for _, p := range pl.Items {
			if ref := metav1.GetControllerOf(&p); ref != nil && ref.UID == rsets[i].UID {
				pods = append(pods, p)
			}
		}
	}
	return rsets, pods, nil
}

func (r *DeploymentReconciler) releaseAll(ctx context.Context, pods []corev1.Pod, reason, note string) (reconcile.Result, error) {
	now := r.now()
	var toRelease []*corev1.Pod
	r.mu.Lock()
	r.pruneRecentReleasesLocked(now)
	for i := range pods {
		p := &pods[i]
		if !HasGate(p) {
			delete(r.recentReleases, p.UID)
			continue
		}
		if _, ok := r.recentReleases[p.UID]; ok {
			continue
		}
		toRelease = append(toRelease, p)
	}
	r.mu.Unlock()

	var errs []error
	requeue, sent := false, 0
	for _, p := range toRelease {
		if sent == r.maxReleases() {
			if err := errors.Join(errs...); err != nil {
				return reconcile.Result{}, err
			}
			return reconcile.Result{RequeueAfter: nextBatch}, nil
		}
		sent++
		retry, err := r.release(ctx, p, policy.Decision{Capacity: policy.CapacityNone}, reason, note)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		requeue = requeue || retry
	}
	if err := errors.Join(errs...); err != nil {
		return reconcile.Result{}, err
	}
	return requeueIf(requeue), nil
}

// newestReplicaSet picks the highest deployment.kubernetes.io/revision; ties
// (or missing revisions) go to the most recently created, then by name.
func newestReplicaSet(rsets []appsv1.ReplicaSet) string {
	if len(rsets) == 0 {
		return ""
	}
	best := slices.MaxFunc(rsets, func(a, b appsv1.ReplicaSet) int {
		ra, rb := policy.Revision(a.Annotations[policy.RevisionAnnotation]), policy.Revision(b.Annotations[policy.RevisionAnnotation])
		if ra != rb {
			if ra < rb {
				return -1
			}
			return 1
		}
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			if a.CreationTimestamp.Before(&b.CreationTimestamp) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return best.Name
}
