package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"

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

type Refiner interface {
	Refine(context.Context, ai.Input, ai.Advice) (ai.Advice, error)
}

type PodReconciler struct {
	client.Client
	Collector EvidenceCollector
	// Refiner is optional. When it fails, the rule-based advice is kept.
	Refiner Refiner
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
	for _, failure := range failures {
		fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s", pod.Namespace, pod.UID, failure.Container, failure.Reason))))
		name := "fix-" + fingerprint[:24]
		existing := &v1.FixSuggestion{}
		err := r.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: name}, existing)
		if err == nil {
			if existing.Spec.Fingerprint != fingerprint {
				return ctrl.Result{}, fmt.Errorf("suggestion name collision: %s/%s", pod.Namespace, name)
			}
			continue
		}
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		collectionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		evidence := r.Collector.Collect(collectionCtx, pod, failure.Container)
		cancel()
		if err := ctx.Err(); err != nil {
			return ctrl.Result{}, err
		}
		input := ai.Input{Reason: failure.Reason, Events: evidence.Events, Logs: evidence.Logs}
		advice := ai.Diagnose(input)
		source := "rules"
		if r.Refiner != nil {
			refineCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			refined, err := r.Refiner.Refine(refineCtx, input, advice)
			cancel()
			// The model may only reword the explanation; a changed action is discarded.
			if err == nil && refined.Action == advice.Action {
				advice, source = refined, "llm"
			}
			// Fall back silently: the error text can echo model output, so it is not logged.
		}
		fix := &v1.FixSuggestion{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: pod.Namespace,
				Labels: map[string]string{ManagedByLabel: ManagedByValue},
			},
			Spec: v1.FixSuggestionSpec{
				Problem: advice.Problem, Reason: advice.Reason,
				Suggestion: advice.Suggestion, Action: advice.Action,
				PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: string(pod.UID),
				ContainerName: failure.Container, FailureReason: failure.Reason, Fingerprint: fingerprint, Source: source,
				Evidence: append(advice.Evidence, evidence.Warnings...),
			},
		}
		// A stable name also makes concurrent creates safe across cache delays.
		if err := r.Create(ctx, fix); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
	}
	if len(failures) > 0 {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	return ctrl.Result{}, nil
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
			if reason == "CrashLoopBackOff" && status.LastTerminationState.Terminated != nil && status.LastTerminationState.Terminated.Reason == "OOMKilled" {
				reason = "OOMKilled"
			}
		}
		if terminated := status.State.Terminated; terminated != nil && (terminated.ExitCode != 0 || terminated.Reason == "OOMKilled") {
			reason = terminated.Reason
			if reason == "" {
				reason = fmt.Sprintf("ExitCode%d", terminated.ExitCode)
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
