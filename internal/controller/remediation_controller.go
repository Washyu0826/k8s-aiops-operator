package controller

import (
	"context"
	"fmt"
	"time"

	v1 "ai-operator/api/v1"
	"ai-operator/internal/memory"
	"ai-operator/internal/metrics"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// VerifyTimeout is how long a rollout may take before it counts as failed.
	VerifyTimeout      = 3 * time.Minute
	verifyPollInterval = 5 * time.Second
	// defaultMemorySoak is how long a memory change must run without a new
	// OOMKilled after its rollout before it counts as Resolved.
	defaultMemorySoak = 10 * time.Minute
	// A workload whose approved changes failed this often within the window is
	// handed to a human: further approvals are refused before any mutation.
	failureBudget       = 2
	failureBudgetWindow = 24 * time.Hour
	// A container that restarted after a matching termination this recently
	// has not shown it recovered; kubelet resets its crash backoff only after
	// the same 10 minutes of uninterrupted running.
	recentFailureWindow = 10 * time.Minute
)

// RemediationReconciler executes and verifies exactly one approved action per
// FixSuggestion. It only acts on Approved/Executing/Verifying suggestions;
// Proposed and terminal phases are left untouched. Every step re-reads live
// cluster state before mutating anything, so a crash or a duplicate reconcile
// never re-applies a change that already happened.
type RemediationReconciler struct {
	client.Client
	// Now defaults to time.Now; overridable so tests can control deadlines.
	Now func() time.Time
	// MemorySoak defaults to defaultMemorySoak.
	MemorySoak time.Duration
}

func (r *RemediationReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *RemediationReconciler) memorySoak() time.Duration {
	if r.MemorySoak > 0 {
		return r.MemorySoak
	}
	return defaultMemorySoak
}

func (r *RemediationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	fix := &v1.FixSuggestion{}
	if err := r.Get(ctx, req.NamespacedName, fix); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	switch fix.Status.Phase {
	case v1.PhaseApproved, v1.PhaseExecuting:
		return r.execute(ctx, fix)
	case v1.PhaseVerifying:
		return r.verify(ctx, fix)
	default:
		return ctrl.Result{}, nil
	}
}

// execute is safe to re-enter at any point. The values being replaced are
// recorded in status.target before the Deployment is touched, and the patch
// is only sent while the live values still differ from the approved ones, so
// resuming after a crash neither double-patches nor loses the rollback point.
func (r *RemediationReconciler) execute(ctx context.Context, fix *v1.FixSuggestion) (ctrl.Result, error) {
	if msg := checkApproval(fix); msg != "" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, msg)
	}
	if fix.Spec.FailureReason == "" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the suggestion has no failure code to re-verify against; handle manually")
	}
	if fix.Spec.Workload.Kind != "Deployment" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the Pod is not managed by a Deployment; automated remediation is not supported for this workload kind")
	}

	deployment := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: fix.Namespace, Name: fix.Spec.Workload.Name}, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseObsolete, "the Deployment no longer exists; no action was taken")
		}
		return ctrl.Result{}, err
	}
	if string(deployment.UID) != fix.Spec.Workload.UID {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseObsolete, "the Deployment was replaced by a new object with the same name; no action was taken")
	}
	index := containerIndex(deployment, fix.Spec.ContainerName)
	if index == -1 {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the target container is no longer present in the workload template")
	}

	if fix.Status.Phase != v1.PhaseExecuting {
		// Re-verify on the workload, not the diagnosed Pod: replicas are replaced
		// routinely, and any of them still failing means the fault persists.
		failing, err := deploymentHasFailure(ctx, r.Client, deployment, fix.Spec.ContainerName, FailureFamily(fix.Spec.FailureReason), r.now())
		if err != nil {
			return ctrl.Result{}, err
		}
		if !failing {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseResolved, "the diagnosed failure is no longer observed on any Pod of the Deployment; no action was taken")
		}
		failed, err := r.recentFailedChanges(ctx, fix)
		if err != nil {
			return ctrl.Result{}, err
		}
		if failed >= failureBudget {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, fmt.Sprintf(
				"%d approved changes to this workload failed in the last %s; automated remediation is locked, hand it to a human", failed, failureBudgetWindow))
		}
		target := &v1.RemediationTarget{
			Kind: "Deployment", Name: deployment.Name, Namespace: deployment.Namespace,
			UID: string(deployment.UID), Container: fix.Spec.ContainerName,
		}
		container := deployment.Spec.Template.Spec.Containers[index]
		switch fix.Spec.Action {
		case "fix_image":
			target.PreviousImage = container.Image
		case "increase_memory":
			live := memoryOf(container)
			if live.Limit == "" {
				return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed,
					"the memory limit is not set in the Deployment template (it likely comes from a LimitRange default); change it manually")
			}
			if !sameQuantity(live.Limit, fix.Spec.Memory.Limit) {
				return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, fmt.Sprintf(
					"the memory limit changed from %s to %s since diagnosis; the approval no longer applies", fix.Spec.Memory.Limit, live.Limit))
			}
			if msg, err := r.checkMemoryPolicy(ctx, fix, deployment); err != nil {
				return ctrl.Result{}, err
			} else if msg != "" {
				return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, msg)
			}
			target.PreviousMemory = &live
		}
		base := fix.DeepCopy()
		fix.Status.Phase = v1.PhaseExecuting
		fix.Status.Message = "applying the approved " + fix.Spec.Action + " change"
		fix.Status.Target = target
		if err := r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}
	if fix.Status.Target == nil {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "execution resumed without a recorded target; handle manually")
	}

	updated := deployment.DeepCopy()
	container := &updated.Spec.Template.Spec.Containers[index]
	changed, msg := applyApproved(container, fix)
	if msg != "" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, msg)
	}
	if changed {
		if err := r.Update(ctx, updated); err != nil {
			if apierrors.IsConflict(err) {
				// Someone else changed the Deployment concurrently; re-read and retry.
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		deployment = updated
	}

	base := fix.DeepCopy()
	now := metav1.NewTime(r.now())
	deadline := metav1.NewTime(r.now().Add(VerifyTimeout))
	fix.Status.Phase = v1.PhaseVerifying
	fix.Status.Applied = true
	fix.Status.AppliedAt = &now
	fix.Status.ExecutedAt = &now
	fix.Status.VerifyDeadline = &deadline
	fix.Status.Message = fmt.Sprintf("%s applied to Deployment %s/%s; waiting for the rollout to become ready", fix.Spec.Action, deployment.Namespace, deployment.Name)
	fix.Status.Target.Generation = deployment.Generation
	if err := r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: verifyPollInterval}, nil
}

// verify polls the target Deployment's own status rather than trusting that
// the earlier API call succeeded; "the PATCH returned 200" is not "the
// workload recovered". A memory change must also survive an observation
// window without a new OOMKilled.
func (r *RemediationReconciler) verify(ctx context.Context, fix *v1.FixSuggestion) (ctrl.Result, error) {
	if fix.Status.Target == nil {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "no remediation target was recorded; cannot verify")
	}
	deployment := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{Namespace: fix.Status.Target.Namespace, Name: fix.Status.Target.Name}, deployment)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseObsolete, "the target Deployment no longer exists")
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	followUps := &v1.FixSuggestionList{}
	if err := r.List(ctx, followUps, client.InNamespace(fix.Namespace), client.MatchingLabels{CausedByLabel: fix.Name}); err != nil {
		return ctrl.Result{}, err
	}
	if len(followUps.Items) > 0 {
		return r.failVerification(ctx, fix, deployment,
			fmt.Sprintf("the approved change was followed by a new failure on the workload (%s)", followUps.Items[0].Name))
	}
	for _, cond := range deployment.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && cond.Status == corev1.ConditionFalse && cond.Reason == "ProgressDeadlineExceeded" {
			return r.failVerification(ctx, fix, deployment, "the rollout exceeded the Deployment's own progress deadline")
		}
	}

	desired := int32(1)
	if deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	ready := deployment.Status.ObservedGeneration >= fix.Status.Target.Generation &&
		deployment.Status.UpdatedReplicas >= desired &&
		deployment.Status.ReadyReplicas >= desired &&
		deployment.Status.Replicas == deployment.Status.UpdatedReplicas

	if readyAt := fix.Status.RolloutReadyAt; readyAt != nil {
		oom, err := deploymentOOMSince(ctx, r.Client, deployment, fix.Status.Target.Container, readyAt.Time)
		if err != nil {
			return ctrl.Result{}, err
		}
		if oom {
			return r.failVerification(ctx, fix, deployment, "the container was OOMKilled again after the memory change rolled out")
		}
		remaining := readyAt.Add(r.memorySoak()).Sub(r.now())
		if remaining > 0 {
			return ctrl.Result{RequeueAfter: min(remaining, verifyPollInterval)}, nil
		}
		if !ready {
			return r.failVerification(ctx, fix, deployment, "the rollout was no longer ready at the end of the observation window")
		}
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseResolved,
			fmt.Sprintf("rollout completed and no OOMKilled for %s; %d/%d replicas ready", r.memorySoak(), deployment.Status.ReadyReplicas, desired))
	}

	if ready {
		if fix.Spec.Action == "increase_memory" {
			base := fix.DeepCopy()
			now := metav1.NewTime(r.now())
			fix.Status.RolloutReadyAt = &now
			fix.Status.Message = fmt.Sprintf("rollout completed; watching for OOMKilled for %s", r.memorySoak())
			if err := r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: verifyPollInterval}, nil
		}
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseResolved,
			fmt.Sprintf("rollout completed; %d/%d replicas ready on the approved image", deployment.Status.ReadyReplicas, desired))
	}

	if fix.Status.VerifyDeadline != nil && r.now().After(fix.Status.VerifyDeadline.Time) {
		return r.failVerification(ctx, fix, deployment, "the rollout did not become ready before the verification deadline")
	}
	return ctrl.Result{RequeueAfter: verifyPollInterval}, nil
}

// failVerification rolls back only when the Deployment's generation is still
// the one our patch produced, i.e. nobody else changed it since. Otherwise the
// later change might depend on the current values, so a human decides.
func (r *RemediationReconciler) failVerification(ctx context.Context, fix *v1.FixSuggestion, deployment *appsv1.Deployment, reason string) (ctrl.Result, error) {
	target := fix.Status.Target
	if deployment.Generation != target.Generation {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, fmt.Sprintf(
			"%s; not rolled back because the Deployment changed after the approved patch (generation %d, now %d); hand it to a human",
			reason, target.Generation, deployment.Generation))
	}
	index := containerIndex(deployment, target.Container)
	if index == -1 {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, reason+"; not rolled back because the container is no longer in the template")
	}
	updated := deployment.DeepCopy()
	container := &updated.Spec.Template.Spec.Containers[index]
	restored := ""
	if target.PreviousImage != "" {
		container.Image = target.PreviousImage
		restored = "image " + target.PreviousImage
	}
	if target.PreviousMemory != nil {
		setMemory(container, *target.PreviousMemory)
		restored = "memory limit " + target.PreviousMemory.Limit
	}
	if restored == "" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, reason+"; nothing was recorded to roll back to")
	}
	if err := r.Update(ctx, updated); err != nil {
		if apierrors.IsConflict(err) {
			// A concurrent writer won; re-evaluate against its generation.
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseRolledBack, fmt.Sprintf("%s; rolled back to the previous %s", reason, restored))
}

func (r *RemediationReconciler) terminal(ctx context.Context, fix *v1.FixSuggestion, phase, message string) error {
	base := fix.DeepCopy()
	now := metav1.NewTime(r.now())
	fix.Status.Phase = phase
	fix.Status.Message = message
	fix.Status.CompletedAt = &now
	if err := r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	metrics.RemediationFinished(fix, base.Status.Phase, now.Time)
	return nil
}

// recentFailedChanges counts other suggestions for the same workload whose
// applied change failed or was rolled back within the budget window.
func (r *RemediationReconciler) recentFailedChanges(ctx context.Context, fix *v1.FixSuggestion) (int, error) {
	list := &v1.FixSuggestionList{}
	if err := r.List(ctx, list, client.InNamespace(fix.Namespace), client.MatchingLabels{WorkloadUIDLabel: fix.Spec.Workload.UID}); err != nil {
		return 0, err
	}
	count := 0
	for _, item := range list.Items {
		if item.Name == fix.Name || !item.Status.Applied || item.Status.CompletedAt == nil {
			continue
		}
		if (item.Status.Phase == v1.PhaseFailed || item.Status.Phase == v1.PhaseRolledBack) &&
			r.now().Sub(item.Status.CompletedAt.Time) < failureBudgetWindow {
			count++
		}
	}
	return count, nil
}

// checkMemoryPolicy re-applies the approval-time bounds against the quotas and
// replica count as they are now.
func (r *RemediationReconciler) checkMemoryPolicy(ctx context.Context, fix *v1.FixSuggestion, deployment *appsv1.Deployment) (string, error) {
	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}
	plan, err := memory.NewPlan(*fix.Spec.Memory, fix.Status.Approval.Memory.Limit, replicas)
	if err != nil {
		return err.Error(), nil
	}
	limitRanges := &corev1.LimitRangeList{}
	if err := r.List(ctx, limitRanges, client.InNamespace(deployment.Namespace)); err != nil {
		return "", err
	}
	quotas := &corev1.ResourceQuotaList{}
	if err := r.List(ctx, quotas, client.InNamespace(deployment.Namespace)); err != nil {
		return "", err
	}
	if err := plan.Validate(limitRanges.Items, quotas.Items); err != nil {
		return "the approved memory change is no longer allowed: " + err.Error(), nil
	}
	return "", nil
}

// checkApproval reports why an approved suggestion cannot be executed.
func checkApproval(fix *v1.FixSuggestion) string {
	approval := fix.Status.Approval
	switch fix.Spec.Action {
	case "fix_image":
		if approval == nil || approval.Image == "" {
			return "no approved image was recorded on this suggestion"
		}
	case "increase_memory":
		if fix.Spec.Memory == nil {
			return "the suggestion has no diagnosed memory baseline"
		}
		if approval == nil || approval.Memory == nil || approval.Memory.Limit == "" {
			return "no approved memory limit was recorded on this suggestion"
		}
	default:
		return fmt.Sprintf("automated execution does not support the %q action; handle manually", fix.Spec.Action)
	}
	return ""
}

// applyApproved sets the approved values on container and reports whether
// anything changed. Memory that is neither the recorded previous value nor
// the approved one means someone else changed it, which stops execution.
func applyApproved(container *corev1.Container, fix *v1.FixSuggestion) (bool, string) {
	switch fix.Spec.Action {
	case "fix_image":
		if container.Image == fix.Status.Approval.Image {
			return false, ""
		}
		container.Image = fix.Status.Approval.Image
		return true, ""
	case "increase_memory":
		live := memoryOf(*container)
		approved := *fix.Status.Approval.Memory
		if sameQuantity(live.Limit, approved.Limit) {
			return false, ""
		}
		if previous := fix.Status.Target.PreviousMemory; previous == nil || !sameQuantity(live.Limit, previous.Limit) {
			return false, fmt.Sprintf("the memory limit was changed to %s by someone else during execution; handle manually", live.Limit)
		}
		// A template without a memory request keeps relying on the API server
		// defaulting it to the limit, so the request still scales with it.
		if live.Request == "" {
			approved.Request = ""
		}
		setMemory(container, approved)
		return true, ""
	}
	return false, ""
}

func containerIndex(deployment *appsv1.Deployment, name string) int {
	for i, c := range deployment.Spec.Template.Spec.Containers {
		if c.Name == name {
			return i
		}
	}
	return -1
}

func memoryOf(container corev1.Container) v1.MemoryResources {
	var out v1.MemoryResources
	if limit, ok := container.Resources.Limits[corev1.ResourceMemory]; ok {
		out.Limit = limit.String()
	}
	if request, ok := container.Resources.Requests[corev1.ResourceMemory]; ok {
		out.Request = request.String()
	}
	return out
}

// setMemory makes the container's memory exactly values: an empty Request
// removes an explicit request, so a rollback never leaves request > limit.
func setMemory(container *corev1.Container, values v1.MemoryResources) {
	if container.Resources.Limits == nil {
		container.Resources.Limits = corev1.ResourceList{}
	}
	container.Resources.Limits[corev1.ResourceMemory] = resource.MustParse(values.Limit)
	if values.Request == "" {
		delete(container.Resources.Requests, corev1.ResourceMemory)
		return
	}
	if container.Resources.Requests == nil {
		container.Resources.Requests = corev1.ResourceList{}
	}
	container.Resources.Requests[corev1.ResourceMemory] = resource.MustParse(values.Request)
}

func sameQuantity(a, b string) bool {
	qa, errA := resource.ParseQuantity(a)
	qb, errB := resource.ParseQuantity(b)
	return errA == nil && errB == nil && qa.Cmp(qb) == 0
}

// deploymentPods returns the Pods of every ReplicaSet the Deployment controls.
func deploymentPods(ctx context.Context, c client.Reader, deployment *appsv1.Deployment) ([]corev1.Pod, error) {
	replicaSets := &appsv1.ReplicaSetList{}
	if err := c.List(ctx, replicaSets, client.InNamespace(deployment.Namespace)); err != nil {
		return nil, err
	}
	owned := map[string]bool{}
	for _, rs := range replicaSets.Items {
		if ref := metav1.GetControllerOf(&rs); ref != nil && ref.UID == deployment.UID {
			owned[rs.Name] = true
		}
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(deployment.Namespace)); err != nil {
		return nil, err
	}
	var out []corev1.Pod
	for _, pod := range pods.Items {
		if ref := metav1.GetControllerOf(&pod); ref != nil && ref.Kind == "ReplicaSet" && owned[ref.Name] {
			out = append(out, pod)
		}
	}
	return out, nil
}

// deploymentHasFailure reports whether any Pod of the Deployment, across all
// of its ReplicaSets, shows a failure of the given family: currently, or as a
// termination within recentFailureWindow that the container restarted from.
// A crash-looping container spends part of every cycle running, so looking
// at the current state alone would sometimes call the failure cleared.
func deploymentHasFailure(ctx context.Context, c client.Reader, deployment *appsv1.Deployment, container, family string, now time.Time) (bool, error) {
	pods, err := deploymentPods(ctx, c, deployment)
	if err != nil {
		return false, err
	}
	for i := range pods {
		for _, failure := range DetectFailures(&pods[i]) {
			if FailureFamily(failure.Reason) == family && (container == "" || failure.Container == container) {
				return true, nil
			}
		}
		statuses := append(append([]corev1.ContainerStatus{}, pods[i].Status.InitContainerStatuses...), pods[i].Status.ContainerStatuses...)
		for _, status := range statuses {
			last := status.LastTerminationState.Terminated
			if last == nil || (container != "" && status.Name != container) || (last.ExitCode == 0 && last.Reason != "OOMKilled") {
				continue
			}
			reason := last.Reason
			if reason == "" {
				reason = fmt.Sprintf("ExitCode%d", last.ExitCode)
			}
			if FailureFamily(reason) == family && now.Sub(last.FinishedAt.Time) < recentFailureWindow {
				return true, nil
			}
		}
	}
	return false, nil
}

// deploymentOOMSince reports whether the container was OOMKilled on any Pod of
// the Deployment after since, including kills already followed by a restart.
func deploymentOOMSince(ctx context.Context, c client.Reader, deployment *appsv1.Deployment, container string, since time.Time) (bool, error) {
	pods, err := deploymentPods(ctx, c, deployment)
	if err != nil {
		return false, err
	}
	for _, pod := range pods {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != container {
				continue
			}
			for _, terminated := range []*corev1.ContainerStateTerminated{status.State.Terminated, status.LastTerminationState.Terminated} {
				if terminated != nil && terminated.Reason == "OOMKilled" && !terminated.FinishedAt.Time.Before(since) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
