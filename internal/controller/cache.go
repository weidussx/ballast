package controller

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weidussx/ballast/internal/policy"
)

// maxRevisionValue bounds the deployment.kubernetes.io/revision value kept
// in the cache. An int64 has at most 19 digits; a longer value counts as a
// missing revision (policy.Revision returns 0 for it anyway).
const maxRevisionValue = 32

// CacheOptions is the manager cache configuration. Deployments and
// ReplicaSets are watched cluster-wide, so each is cut down to the fields
// the reconcilers read before it is stored; Pods are limited to the ones
// Ballast labelled. managedFields are stripped from everything.
func CacheOptions() (cache.Options, error) {
	managed, err := labels.NewRequirement(policy.LabelCapacity, selection.Exists, nil)
	if err != nil {
		return cache.Options{}, fmt.Errorf("pod label selector: %w", err)
	}
	return cache.Options{
		DefaultTransform: cache.TransformStripManagedFields(),
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}:        {Label: labels.NewSelector().Add(*managed)},
			&appsv1.Deployment{}: {Transform: TransformDeployment},
			&appsv1.ReplicaSet{}: {Transform: TransformReplicaSet},
		},
	}, nil
}

// TransformDeployment keeps what the Deployment reconciler, the safety valve
// and Event references use: identity, spec.replicas, and the two Ballast
// annotations of the Pod template. Anything else passes through unchanged.
func TransformDeployment(in any) (any, error) {
	d, ok := in.(*appsv1.Deployment)
	if !ok {
		return in, nil
	}
	out := &appsv1.Deployment{
		TypeMeta:   d.TypeMeta,
		ObjectMeta: identity(&d.ObjectMeta),
		Spec: appsv1.DeploymentSpec{
			Replicas: d.Spec.Replicas,
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: ballastAnnotations(d.Spec.Template.Annotations)}},
		},
	}
	return out, nil
}

// TransformReplicaSet keeps what the reconcilers read from a ReplicaSet:
// identity, its controller owner reference (indexes, owner mapping and UID
// checks only look at the controller), the revision annotation,
// spec.replicas and status.replicas. The Pod template is dropped.
func TransformReplicaSet(in any) (any, error) {
	rs, ok := in.(*appsv1.ReplicaSet)
	if !ok {
		return in, nil
	}
	out := &appsv1.ReplicaSet{
		TypeMeta:   rs.TypeMeta,
		ObjectMeta: identity(&rs.ObjectMeta),
		Spec:       appsv1.ReplicaSetSpec{Replicas: rs.Spec.Replicas},
		Status:     appsv1.ReplicaSetStatus{Replicas: rs.Status.Replicas},
	}
	if ref := metav1.GetControllerOfNoCopy(rs); ref != nil {
		out.OwnerReferences = []metav1.OwnerReference{*ref}
	}
	if v, ok := rs.Annotations[policy.RevisionAnnotation]; ok && len(v) <= maxRevisionValue {
		out.Annotations = map[string]string{policy.RevisionAnnotation: v}
	}
	return out, nil
}

// identity copies the metadata every cached object needs: the key, the UID
// (owner checks, Event references), resourceVersion (Event references) and
// timestamps (newest-ReplicaSet tie-break).
func identity(m *metav1.ObjectMeta) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:              m.Name,
		Namespace:         m.Namespace,
		UID:               m.UID,
		ResourceVersion:   m.ResourceVersion,
		Generation:        m.Generation,
		CreationTimestamp: m.CreationTimestamp,
		DeletionTimestamp: m.DeletionTimestamp,
	}
}

// ballastAnnotations returns the on-demand and others annotations. A value
// longer than policy.MaxAnnotationValue is invalid whatever it holds, so
// only a truncated copy (still invalid, since it ends in "…") is kept.
func ballastAnnotations(in map[string]string) map[string]string {
	var out map[string]string
	for _, k := range []string{policy.AnnotationOnDemand, policy.AnnotationOthers} {
		v, ok := in[k]
		if !ok {
			continue
		}
		if len(v) > policy.MaxAnnotationValue {
			v = policy.Truncate(v)
		}
		if out == nil {
			out = make(map[string]string, 2)
		}
		out[k] = v
	}
	return out
}
