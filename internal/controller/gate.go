package controller

import (
	"context"
	"fmt"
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
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/weidussx/ballast/internal/metrics"
	"github.com/weidussx/ballast/internal/policy"
)

// ownerGrace is how long a gated Pod whose ReplicaSet or Deployment is not
// in the cache yet is given before it counts as having an unsupported owner.
const ownerGrace = 10 * time.Second

// GateReconciler is the safety valve. It watches every gated Pod on its own,
// so a Pod is released even when its Deployment can't be reconciled: it
// warns after WarnAfter and releases with no capacity constraint after
// Timeout. It also releases gated Pods whose owner chain is not a
// Deployment (for example a bare ReplicaSet).
type GateReconciler struct {
	Client    client.Client
	Recorder  events.EventRecorder
	Releaser  *Releaser
	WarnAfter time.Duration
	Timeout   time.Duration
	// MaxConcurrentReconciles is the number of Pods handled in parallel
	// (default 1). The same Pod is never on two workers at once.
	MaxConcurrentReconciles int
	Now                     func() time.Time

	warned sync.Map // Pod namespace/name → struct{}; GateSlow is emitted once per Pod
}

// gatedPredicate passes gated Pods, the update that removes the gate and
// deletes, so Reconcile can drop its GateSlow bookkeeping.
var gatedPredicate = predicate.Funcs{
	CreateFunc:  func(e event.CreateEvent) bool { return gated(e.Object) },
	UpdateFunc:  func(e event.UpdateEvent) bool { return gated(e.ObjectOld) || gated(e.ObjectNew) },
	DeleteFunc:  func(event.DeleteEvent) bool { return true },
	GenericFunc: func(e event.GenericEvent) bool { return gated(e.Object) },
}

func gated(o client.Object) bool {
	p, ok := o.(*corev1.Pod)
	return ok && HasGate(p)
}

// SetupWithManager watches Pods that carry Ballast's gate.
func (r *GateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("gate").
		For(&corev1.Pod{}, builder.WithPredicates(gatedPredicate)).
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}

// Reconcile implements the safety valve.
func (r *GateReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var pod corev1.Pod
	if err := r.Client.Get(ctx, req.NamespacedName, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			r.warned.Delete(req.NamespacedName)
		}
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !HasGate(&pod) {
		r.warned.Delete(req.NamespacedName)
		return reconcile.Result{}, nil
	}
	age := r.now().Sub(pod.CreationTimestamp.Time)

	if age >= r.Timeout {
		note := fmt.Sprintf("still gated after %s (limit %s); released with no capacity constraint so the Pod can run", age.Round(time.Second), r.Timeout)
		return r.release(ctx, &pod, metrics.ReasonTimeout, note)
	}

	supported, err := r.ownedByDeployment(ctx, &pod)
	if err != nil {
		return reconcile.Result{}, err
	}
	if !supported {
		if age < ownerGrace {
			return reconcile.Result{RequeueAfter: min(ownerGrace, r.Timeout) - age}, nil
		}
		note := "owner is not a Deployment's ReplicaSet (Ballast v1 manages Deployments only); released with no capacity constraint"
		return r.release(ctx, &pod, metrics.ReasonUnsupportedOwner, note)
	}

	if age >= r.WarnAfter {
		if _, already := r.warned.LoadOrStore(req.NamespacedName, struct{}{}); !already {
			metrics.GateSlow.WithLabelValues(pod.Namespace).Inc()
			r.Recorder.Eventf(&pod, nil, corev1.EventTypeWarning, EventGateSlow, "Wait",
				"gated for %s; Ballast releases it with no capacity constraint at %s", age.Round(time.Second), r.Timeout)
		}
		return reconcile.Result{RequeueAfter: r.Timeout - age}, nil
	}
	return reconcile.Result{RequeueAfter: r.WarnAfter - age}, nil
}

func (r *GateReconciler) release(ctx context.Context, pod *corev1.Pod, reason, note string) (reconcile.Result, error) {
	err := r.Releaser.Release(ctx, pod, policy.Decision{Capacity: policy.CapacityNone}, reason, note)
	if apierrors.IsConflict(err) {
		return reconcile.Result{RequeueAfter: time.Second}, nil
	}
	if err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	r.warned.Delete(client.ObjectKeyFromObject(pod))
	return reconcile.Result{}, nil
}

// ownedByDeployment reports whether pod's controller is a ReplicaSet that is
// itself controlled by a Deployment, all present in the cache with matching
// APIVersion and UID.
func (r *GateReconciler) ownedByDeployment(ctx context.Context, pod *corev1.Pod) (bool, error) {
	ref := metav1.GetControllerOf(pod)
	if ref == nil || ref.APIVersion != appsv1.SchemeGroupVersion.String() || ref.Kind != "ReplicaSet" {
		return false, nil
	}
	var rs appsv1.ReplicaSet
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: ref.Name}, &rs); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if rs.UID != ref.UID {
		return false, nil
	}
	dref := metav1.GetControllerOf(&rs)
	if dref == nil || dref.APIVersion != appsv1.SchemeGroupVersion.String() || dref.Kind != "Deployment" {
		return false, nil
	}
	var d appsv1.Deployment
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: dref.Name}, &d); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if d.UID != dref.UID {
		return false, nil
	}
	return true, nil
}

func (r *GateReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}
