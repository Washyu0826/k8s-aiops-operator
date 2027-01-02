package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	FingerprintLabel = "ai-operator.io/fingerprint"
	WorkloadUIDLabel = "ai-operator.io/workload-uid"
	CausedByLabel    = "ai-operator.io/caused-by"
	SequenceLabel    = "ai-operator.io/sequence"

	// incidentCooldown is how long after a suggestion closes that the same
	// failure is merged into it instead of opening a new suggestion.
	incidentCooldown = 30 * time.Minute
	maxAffectedPods  = 10
)

// errWorkloadPending means the Pod's ReplicaSet is not in the cache yet. The
// Pod is retried shortly instead of being filed under a partial identity.
var errWorkloadPending = errors.New("owning ReplicaSet is not observed yet")

// FailureFamily maps failure codes that describe the same fault at different
// moments to one value. A crashing container reports Error on its first exit
// and CrashLoopBackOff once restarts back off; both are one incident.
func FailureFamily(reason string) string {
	switch reason {
	case "ImagePullFailure":
		return "image-pull"
	case "OOMKilled":
		return "oom"
	case "CrashLoopBackOff", "Error":
		return "crash"
	case "CreateContainerConfigError", "CreateContainerError", "RunContainerError", "StartError", "ContainerCannotRun":
		return "config"
	case "Unschedulable":
		return "scheduling"
	}
	if strings.HasPrefix(reason, "ExitCode") {
		return "crash"
	}
	return strings.ToLower(reason)
}

// resolveWorkload walks from the Pod to its nearest controller. Deployments
// are reached through their ReplicaSet; every other controller kind is taken
// directly from the Pod's controller reference.
func resolveWorkload(ctx context.Context, c client.Reader, pod *corev1.Pod) (v1.WorkloadRef, error) {
	ref := metav1.GetControllerOf(pod)
	if ref == nil {
		return v1.WorkloadRef{Kind: "Pod", Name: pod.Name, UID: string(pod.UID)}, nil
	}
	switch ref.Kind {
	case "ReplicaSet":
		rs := replicaSetMetadata()
		if err := c.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: ref.Name}, rs); err != nil {
			if apierrors.IsNotFound(err) {
				return v1.WorkloadRef{}, errWorkloadPending
			}
			return v1.WorkloadRef{}, err
		}
		if owner := metav1.GetControllerOf(rs); owner != nil && owner.Kind == "Deployment" {
			return v1.WorkloadRef{Kind: "Deployment", Name: owner.Name, UID: string(owner.UID), Revision: pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]}, nil
		}
		return v1.WorkloadRef{Kind: "ReplicaSet", Name: rs.Name, UID: string(rs.UID)}, nil
	case "StatefulSet", "DaemonSet":
		return v1.WorkloadRef{Kind: ref.Kind, Name: ref.Name, UID: string(ref.UID), Revision: pod.Labels[appsv1.ControllerRevisionHashLabelKey]}, nil
	default:
		return v1.WorkloadRef{Kind: ref.Kind, Name: ref.Name, UID: string(ref.UID)}, nil
	}
}

// incidentFingerprint is stable across Pod replacements within one template
// revision; a new revision that fails again is a new incident.
func incidentFingerprint(namespace string, workload v1.WorkloadRef, container, family string) string {
	key := strings.Join([]string{namespace, workload.Kind, workload.UID, workload.Revision, container, family}, "/")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func suggestionName(fingerprint string, sequence int) string {
	return fmt.Sprintf("fix-%s-%d", fingerprint[:20], sequence)
}

// withinCooldown reports whether a recurrence should be merged into fix.
// Open suggestions always absorb recurrences.
func withinCooldown(fix *v1.FixSuggestion, now time.Time) bool {
	if !v1.IsTerminalPhase(fix.Status.Phase) {
		return true
	}
	closed := fix.CreationTimestamp.Time
	if fix.Status.CompletedAt != nil {
		closed = fix.Status.CompletedAt.Time
	}
	return now.Sub(closed) < incidentCooldown
}

func containerRestarts(pod *corev1.Pod, container string) int32 {
	statuses := append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...)
	for _, status := range append(statuses, pod.Status.ContainerStatuses...) {
		if status.Name == container {
			return status.RestartCount
		}
	}
	return 0
}

// recordPod adds or refreshes pod in the affected list. It reports false when
// nothing changed, so repeated observations do not rewrite status.
func recordPod(status *v1.FixSuggestionStatus, pod *corev1.Pod, container string, now metav1.Time) bool {
	restarts := containerRestarts(pod, container)
	for i := range status.AffectedPods {
		if status.AffectedPods[i].UID != string(pod.UID) {
			continue
		}
		if status.AffectedPods[i].Restarts == restarts {
			return false
		}
		status.AffectedPods[i].Restarts = restarts
		status.AffectedPods[i].LastSeen = &now
		status.LastSeen = &now
		return true
	}
	status.Occurrences++
	status.AffectedPods = append(status.AffectedPods, v1.AffectedPod{Name: pod.Name, UID: string(pod.UID), Restarts: restarts, LastSeen: &now})
	if len(status.AffectedPods) > maxAffectedPods {
		status.AffectedPods = status.AffectedPods[len(status.AffectedPods)-maxAffectedPods:]
	}
	status.LastSeen = &now
	return true
}

// findCause returns the most recent applied change on the same Deployment that
// produced a different template revision before this Pod was created.
func findCause(candidates []v1.FixSuggestion, workload v1.WorkloadRef, pod *corev1.Pod, now time.Time) *v1.FixSuggestion {
	if workload.Kind != "Deployment" {
		return nil
	}
	var cause *v1.FixSuggestion
	for i := range candidates {
		c := &candidates[i]
		if !c.Status.Applied || c.Status.ExecutedAt == nil || c.Spec.Workload.Revision == workload.Revision {
			continue
		}
		if pod.CreationTimestamp.Time.Before(c.Status.ExecutedAt.Time) {
			continue
		}
		if c.Status.Phase != v1.PhaseVerifying && !(v1.IsTerminalPhase(c.Status.Phase) && withinCooldown(c, now)) {
			continue
		}
		if cause == nil || c.Status.ExecutedAt.After(cause.Status.ExecutedAt.Time) {
			cause = c
		}
	}
	return cause
}
