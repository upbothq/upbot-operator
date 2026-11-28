package controller

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// IncidentContextCache keeps the objects the incident context watches across the whole cluster as
// small as what it reads: the cache holds every pod and workload, a big cluster would not fit in the
// operator's memory with their full specs.
func IncidentContextCache() map[client.Object]cache.ByObject {
	return map[client.Object]cache.ByObject{
		&corev1.Pod{}:         {Transform: trimPod},
		&appsv1.Deployment{}:  {Transform: trimWorkload},
		&appsv1.StatefulSet{}: {Transform: trimWorkload},
		&appsv1.DaemonSet{}:   {Transform: trimWorkload},
		// Only the Warning events: the Normal ones are most of a cluster's events
		&corev1.Event{}: {
			Field:     fields.OneTermEqualSelector("type", corev1.EventTypeWarning),
			Transform: cache.TransformStripManagedFields(),
		},
	}
}

// trimContainers keeps the name and image of each container.
func trimContainers(containers []corev1.Container) []corev1.Container {
	trimmed := make([]corev1.Container, len(containers))
	for i, container := range containers {
		trimmed[i] = corev1.Container{Name: container.Name, Image: container.Image}
	}
	return trimmed
}

// trimPod keeps the labels, the node, the containers' names and images, and the status.
func trimPod(object any) (any, error) {
	pod, ok := object.(*corev1.Pod)
	if !ok {
		return object, nil
	}
	pod.ManagedFields = nil
	pod.Annotations = nil
	pod.Spec = corev1.PodSpec{NodeName: pod.Spec.NodeName, Containers: trimContainers(pod.Spec.Containers)}
	pod.Status.InitContainerStatuses = nil
	pod.Status.EphemeralContainerStatuses = nil
	return pod, nil
}

// trimWorkload keeps a workload's selector, pod labels, containers' names and images, and status.
func trimWorkload(object any) (any, error) {
	switch workload := object.(type) {
	case *appsv1.Deployment:
		workload.ManagedFields = nil
		workload.Spec.Template.Annotations = nil
		workload.Spec.Template.Spec = corev1.PodSpec{Containers: trimContainers(workload.Spec.Template.Spec.Containers)}
	case *appsv1.StatefulSet:
		workload.ManagedFields = nil
		workload.Spec.Template.Annotations = nil
		workload.Spec.Template.Spec = corev1.PodSpec{Containers: trimContainers(workload.Spec.Template.Spec.Containers)}
		workload.Spec.VolumeClaimTemplates = nil
	case *appsv1.DaemonSet:
		workload.ManagedFields = nil
		workload.Spec.Template.Annotations = nil
		workload.Spec.Template.Spec = corev1.PodSpec{Containers: trimContainers(workload.Spec.Template.Spec.Containers)}
	}
	return object, nil
}
