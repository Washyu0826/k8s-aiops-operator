package controller

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CacheOptions keeps the operator's copy of the namespace small. Memory is what
// limits how many workloads it can watch, and running out of it is not a slow
// answer but an outage: the restarted process loads the same objects and runs
// out again. So the cache holds only what is read:
//
//   - Pods without most of their spec (trimPod).
//   - ReplicaSets as metadata, because Kubernetes keeps ten old ones, each with a
//     full Pod template, for every Deployment. See replicaSetMetadata.
//   - Deployments whole, because they are written back.
//   - Nothing with managed fields.
func CacheOptions(namespace string) cache.Options {
	return cache.Options{
		DefaultNamespaces: map[string]cache.Config{namespace: {}},
		DefaultTransform:  cache.TransformStripManagedFields(),
		ByObject:          map[client.Object]cache.ByObject{&corev1.Pod{}: {Transform: trimPod}},
	}
}

// trimPod removes what the operator does not read. A Pod from the cache must
// therefore never be written; the operator has no permission to do so either.
func trimPod(object any) (any, error) {
	pod, ok := object.(*corev1.Pod)
	if !ok {
		return object, nil
	}
	pod.ManagedFields, pod.Annotations = nil, nil
	pod.Spec = corev1.PodSpec{
		NodeName: pod.Spec.NodeName, InitContainers: trimContainers(pod.Spec.InitContainers), Containers: trimContainers(pod.Spec.Containers),
	}
	return pod, nil
}

func trimContainers(containers []corev1.Container) []corev1.Container {
	var trimmed []corev1.Container
	for _, c := range containers {
		trimmed = append(trimmed, corev1.Container{Name: c.Name, Image: c.Image, Resources: c.Resources})
	}
	return trimmed
}

// replicaSetMetadata makes the client read, watch and cache only the metadata of
// ReplicaSets, which says what they belong to. Reading an *appsv1.ReplicaSet
// through the cached client would start a second watch for whole objects.
func replicaSetMetadata() *metav1.PartialObjectMetadata {
	rs := &metav1.PartialObjectMetadata{}
	rs.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))
	return rs
}

func replicaSetMetadataList() *metav1.PartialObjectMetadataList {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("ReplicaSetList"))
	return list
}
