package controller

import (
	"context"
	"fmt"

	v1 "ai-operator/api/v1"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// memoryBaseline returns the container's memory when every increase_memory
// precondition holds: the container itself was OOMKilled, it has a memory
// limit, and its node reports no MemoryPressure. Otherwise it returns nil and
// the reason, which is recorded as evidence for the reviewer.
//
// Reading the Node needs an optional ClusterRole. Without it (nodes nil, or a
// Forbidden error) the precondition cannot be established, so no memory
// change is offered.
func memoryBaseline(ctx context.Context, nodes client.Reader, pod *corev1.Pod, container string) (*v1.MemoryResources, string) {
	var spec *corev1.Container
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == container {
			spec = &pod.Spec.Containers[i]
		}
	}
	if spec == nil {
		return nil, "only application containers (not init containers) are eligible for a memory change"
	}
	limit, ok := spec.Resources.Limits[corev1.ResourceMemory]
	if !ok || limit.IsZero() {
		return nil, "the container has no memory limit, so the OOM kill was not caused by its own limit"
	}
	if nodes == nil || pod.Spec.NodeName == "" {
		return nil, "node memory pressure could not be checked (node read access is not configured)"
	}
	node := &corev1.Node{}
	if err := nodes.Get(ctx, client.ObjectKey{Name: pod.Spec.NodeName}, node); err != nil {
		return nil, "node memory pressure could not be checked (the Node could not be read)"
	}
	pressure := corev1.ConditionUnknown
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeMemoryPressure {
			pressure = condition.Status
		}
	}
	if pressure != corev1.ConditionFalse {
		return nil, fmt.Sprintf("node %s reports MemoryPressure=%s; only a node confirmed free of memory pressure rules out node-level causes", node.Name, pressure)
	}
	baseline := &v1.MemoryResources{Limit: limit.String()}
	if request, ok := spec.Resources.Requests[corev1.ResourceMemory]; ok {
		baseline.Request = request.String()
	}
	return baseline, ""
}
