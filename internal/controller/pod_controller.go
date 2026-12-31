package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"
	"ai-operator/internal/metrics"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const ManagedByLabel = "ai-operator.io/managed-by"
const ManagedByValue = "ai-operator"

type Failure struct {
	Container string
	Reason    string
}

type Evidence struct {
	Events   string
	Logs     string
	Warnings []string
}

type EvidenceCollector interface {
	Collect(context.Context, *corev1.Pod, string) Evidence
}

type PodReconciler struct {
	client.Client
	Collector EvidenceCollector
	// Nodes reads Nodes for the increase_memory precondition; optional. It
	// should be an uncached reader: the operator only has get on nodes.
	Nodes client.Reader
	// Now defaults to time.Now; overridable so tests can control the cooldown.
	Now func() time.Time
}

func (r *PodReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *PodReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pod := &corev1.Pod{}
	if err := r.Get(ctx, req.NamespacedName, pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase == corev1.PodSucceeded {
		return ctrl.Result{}, nil
	}
	failures := DetectFailures(pod)
	if len(failures) == 0 {
		return ctrl.Result{}, nil
	}
	workload, err := resolveWorkload(ctx, r.Client, pod)
	if errors.Is(err, errWorkloadPending) {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, failure := range failures {
		if err := r.observe(ctx, pod, workload, failure); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

// observe merges the failure into the workload's current incident, or opens
// the next one when there is none or the last one closed beyond the cooldown.
func (r *PodReconciler) observe(ctx context.Context, pod *corev1.Pod, workload v1.WorkloadRef, failure Failure) error {
	family := FailureFamily(failure.Reason)
	fingerprint := incidentFingerprint(pod.Namespace, workload, failure.Container, family)
	existing := &v1.FixSuggestionList{}
	if err := r.List(ctx, existing, client.InNamespace(pod.Namespace), client.MatchingLabels{FingerprintLabel: fingerprint[:40]}); err != nil {
		return err
	}
	var latest *v1.FixSuggestion
	sequence := 0
	for i := range existing.Items {
		item := &existing.Items[i]
		if item.Spec.Fingerprint != fingerprint {
			continue
		}
		if n, _ := strconv.Atoi(item.Labels[SequenceLabel]); n > sequence {
			sequence, latest = n, item
		}
	}
	now := r.now()
	if latest != nil && withinCooldown(latest, now) {
		base := latest.DeepCopy()
		if !recordPod(&latest.Status, pod, failure.Container, metav1.NewTime(now)) {
			return nil
		}
		return r.Status().Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	}

	collectionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	evidence := r.Collector.Collect(collectionCtx, pod, failure.Container)
	cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	input := ai.Input{Reason: failure.Reason, Events: evidence.Events, Logs: evidence.Logs}
	advice := ai.Diagnose(input)
	var baseline *v1.MemoryResources
	if failure.Reason == "OOMKilled" {
		var why string
		var err error
		if baseline, why, err = memoryBaseline(ctx, r.Nodes, pod, failure.Container); err != nil {
			return err
		}
		if baseline != nil {
			advice.Action = "increase_memory"
			advice.Suggestion = fmt.Sprintf("The container exceeded its own %s limit on a node without memory pressure. "+
				"Approve a limit between 1.25x and 2x the current one; the request scales with it.", baseline.Limit)
			advice.Evidence = append(advice.Evidence, "increase_memory preconditions held: OOMKilled, memory limit "+baseline.Limit+", node MemoryPressure=False.")
		} else {
			advice.Evidence = append(advice.Evidence, "No memory change offered: "+why+".")
		}
	}
	sequence++
	labels := map[string]string{
		ManagedByLabel:   ManagedByValue,
		FingerprintLabel: fingerprint[:40],
		WorkloadUIDLabel: workload.UID,
		SequenceLabel:    strconv.Itoa(sequence),
	}
	causedBy := ""
	if workload.Kind == "Deployment" {
		related := &v1.FixSuggestionList{}
		if err := r.List(ctx, related, client.InNamespace(pod.Namespace), client.MatchingLabels{WorkloadUIDLabel: workload.UID}); err != nil {
			return err
		}
		if cause := findCause(related.Items, workload, pod, now); cause != nil {
			causedBy = cause.Name
			labels[CausedByLabel] = cause.Name
		}
	}
	fix := &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: suggestionName(fingerprint, sequence), Namespace: pod.Namespace, Labels: labels},
		Spec: v1.FixSuggestionSpec{
			Problem: advice.Problem, Reason: advice.Reason,
			Suggestion: advice.Suggestion, Action: advice.Action,
			PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: string(pod.UID),
			ContainerName: failure.Container, FailureReason: failure.Reason, FailureFamily: family,
			Workload: workload, Fingerprint: fingerprint, CausedBy: causedBy, Memory: baseline,
			Evidence: append(advice.Evidence, evidence.Warnings...),
		},
	}
	// The name is derived from fingerprint and sequence, so a create racing a
	// stale cache fails with AlreadyExists instead of duplicating the incident.
	if err := r.Create(ctx, fix); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	var failedAt time.Time
	if latest == nil && (family == "crash" || family == "oom") {
		failedAt = terminatedAt(pod, failure.Container)
	}
	metrics.IncidentOpened(fix, failedAt, r.now())
	return nil
}

// terminatedAt is when the container last exited, or zero if it never did.
func terminatedAt(pod *corev1.Pod, container string) time.Time {
	statuses := append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...)
	for _, status := range append(statuses, pod.Status.ContainerStatuses...) {
		if status.Name != container {
			continue
		}
		for _, terminated := range []*corev1.ContainerStateTerminated{status.State.Terminated, status.LastTerminationState.Terminated} {
			if terminated != nil {
				return terminated.FinishedAt.Time
			}
		}
	}
	return time.Time{}
}

// neverStarted recognizes the termination recorded for a container whose
// process could not be started, e.g. because the command does not exist. The
// kubelet first shows it as RunContainerError and then as CrashLoopBackOff,
// although nothing ever ran and crashed. containerd reports StartError,
// cri-dockerd ContainerCannotRun.
func neverStarted(terminationReason string) bool {
	return terminationReason == "StartError" || terminationReason == "ContainerCannotRun"
}

func DetectFailures(pod *corev1.Pod) []Failure {
	var failures []Failure
	statuses := append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...)
	statuses = append(statuses, pod.Status.ContainerStatuses...)
	for _, status := range statuses {
		reason := ""
		if waiting := status.State.Waiting; waiting != nil {
			switch waiting.Reason {
			case "ImagePullBackOff", "ErrImagePull":
				reason = "ImagePullFailure"
			case "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
				reason = waiting.Reason
			}
			if last := status.LastTerminationState.Terminated; reason == "CrashLoopBackOff" && last != nil {
				switch {
				case last.Reason == "OOMKilled":
					reason = "OOMKilled"
				case neverStarted(last.Reason):
					reason = "RunContainerError"
				}
			}
		}
		if terminated := status.State.Terminated; terminated != nil && (terminated.ExitCode != 0 || terminated.Reason == "OOMKilled") {
			reason = terminated.Reason
			switch {
			case reason == "":
				reason = fmt.Sprintf("ExitCode%d", terminated.ExitCode)
			case neverStarted(reason):
				reason = "RunContainerError"
			}
		}
		if reason != "" {
			failures = append(failures, Failure{Container: status.Name, Reason: reason})
		}
	}
	if len(failures) == 0 && pod.Status.Phase == corev1.PodFailed {
		reason := pod.Status.Reason
		if reason == "" {
			reason = "PodFailed"
		}
		failures = append(failures, Failure{Reason: reason})
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse && condition.Reason == "Unschedulable" {
			failures = append(failures, Failure{Reason: "Unschedulable"})
		}
	}
	return failures
}
