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
	// How soon to look again when the cache has not caught up with the change
	// being verified.
	cacheLag = time.Second
)

// RemediationReconciler executes and verifies exactly one approved action per
// FixSuggestion. It only acts on Approved/Executing/Verifying suggestions;
// Proposed and terminal phases are left untouched. Every step re-reads live
// cluster state before mutating anything, so a crash or a duplicate reconcile
// never re-applies a change that already happened.
type RemediationReconciler struct {
	client.Client
	// Live is an uncached reader, for what the cache leaves out (see CacheOptions).
	Live client.Reader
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

// execute is safe to re-enter at any point. The values being replaced and the
// generation they were read at are recorded in status.target before the
// Deployment is touched, and the change carries a mark (see ChangeAnnotation).
// After a restart those two say which of three things happened: the change is
// there, nobody has touched the Deployment yet, or somebody else has.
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
	resuming := fix.Status.Phase == v1.PhaseExecuting
	if resuming && fix.Status.Target == nil {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "execution resumed without a recorded target; handle manually")
	}

	deployment := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{Namespace: fix.Namespace, Name: fix.Spec.Workload.Name}, deployment)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if gone := apierrors.IsNotFound(err); gone || string(deployment.UID) != fix.Spec.Workload.UID {
		msg := "the Deployment was replaced by a new object with the same name"
		if gone {
			msg = "the Deployment no longer exists"
		}
		if resuming {
			msg += "; the approved change may have been applied before that"
		} else {
			msg += "; no action was taken"
		}
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseObsolete, msg)
	}

	if resuming {
		if made := changeBy(fix, deployment); made != nil {
			return r.recordApplied(ctx, fix, made.Generation, made.At)
		}
		// An older generation is a cache that lags; the write below then conflicts.
		switch before := fix.Status.Target.Generation; {
		case deployment.Generation == before+1:
			// Exactly one change since, and it has no mark: it was not ours.
			base := fix.DeepCopy()
			fix.Status.Target = nil
			return ctrl.Result{}, r.finish(ctx, base, fix, v1.PhaseFailed,
				"someone else changed the Deployment before the approved change could be applied; nothing was changed")
		case deployment.Generation > before:
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, fmt.Sprintf(
				"someone else changed the Deployment while the approved change was being applied (generation %d, now %d); it may have been applied and replaced, check the workload",
				before, deployment.Generation))
		}
	}
	index := containerIndex(deployment, fix.Spec.ContainerName)
	if index == -1 {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the target container is no longer present in the workload template")
	}

	if !resuming {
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
			UID: string(deployment.UID), Generation: deployment.Generation, Container: fix.Spec.ContainerName,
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
		current, err := onDiagnosedRevision(ctx, r.Client, r.Live, deployment, fix.Spec.Workload.Revision)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !current {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed,
				"the Deployment has a new revision since the failure was diagnosed, so the approval no longer applies; nothing was changed")
		}
		if hasApproved(container, fix) {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the approved value is the one that is already failing; nothing was changed")
		}
		base := fix.DeepCopy()
		fix.Status.Phase = v1.PhaseExecuting
		fix.Status.Message = "applying the approved " + fix.Spec.Action + " change"
		fix.Status.Target = target
		if err := r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}

	updated := deployment.DeepCopy()
	applyApproved(&updated.Spec.Template.Spec.Containers[index], fix)
	now := metav1.NewTime(r.now())
	if err := (change{Suggestion: fix.Name, UID: fix.UID, Step: stepApplied, At: now}).mark(updated); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Update(ctx, updated); err != nil {
		if apierrors.IsConflict(err) {
			// Usually only the Deployment's status moved. Read it again and decide.
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return r.recordApplied(ctx, fix, updated.Generation, now)
}

// recordApplied notes on the suggestion that its change is on the Deployment.
// The time is that of the change: Pods created since then are its result.
func (r *RemediationReconciler) recordApplied(ctx context.Context, fix *v1.FixSuggestion, generation int64, at metav1.Time) (ctrl.Result, error) {
	base := fix.DeepCopy()
	deadline := metav1.NewTime(r.now().Add(VerifyTimeout))
	fix.Status.Phase = v1.PhaseVerifying
	fix.Status.Applied = true
	fix.Status.AppliedAt = &at
	fix.Status.ExecutedAt = &at
	fix.Status.VerifyDeadline = &deadline
	fix.Status.Message = fmt.Sprintf("%s applied to Deployment %s/%s; waiting for the rollout to become ready", fix.Spec.Action, fix.Status.Target.Namespace, fix.Status.Target.Name)
	fix.Status.Target.Generation = generation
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
	if target := fix.Status.Target; target.UID != "" && string(deployment.UID) != target.UID {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseObsolete, "the target Deployment was replaced by a new object with the same name")
	}
	if made := changeBy(fix, deployment); made != nil && made.Step == stepRolledBack {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseRolledBack, made.Reason)
	}
	if deployment.Generation < fix.Status.Target.Generation {
		return ctrl.Result{RequeueAfter: cacheLag}, nil
	}
	index := containerIndex(deployment, fix.Status.Target.Container)
	if index == -1 || !hasApproved(deployment.Spec.Template.Spec.Containers[index], fix) {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseObsolete,
			"someone else replaced the approved value before the rollout was verified; it was left as it is, and the approved change has no result")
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
		if cond.Type == appsv1.DeploymentProgressing && cond.Status == corev1.ConditionFalse && cond.Reason == "ProgressDeadlineExceeded" &&
			aboutThisRollout(fix, deployment, cond) {
			return r.failVerification(ctx, fix, deployment, "the rollout exceeded the Deployment's own progress deadline")
		}
	}

	desired := int32(1)
	if deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	// Zero replicas are always "ready", which proves nothing about the change.
	ready := desired > 0 && deployment.Status.ObservedGeneration >= fix.Status.Target.Generation &&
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

// aboutThisRollout tells a deadline missed by our change from one missed before
// it. A broken rollout exceeds its deadline after ten minutes, which is often
// before anyone approves a fix, and the condition stays on the Deployment until
// the next rollout makes progress.
func aboutThisRollout(fix *v1.FixSuggestion, deployment *appsv1.Deployment, cond appsv1.DeploymentCondition) bool {
	return deployment.Status.ObservedGeneration >= fix.Status.Target.Generation &&
		(fix.Status.ExecutedAt == nil || cond.LastUpdateTime.After(fix.Status.ExecutedAt.Time))
}

// failVerification rolls back only when the Deployment's generation is still
// the one our patch produced, i.e. nobody else changed it since. Otherwise the
// later change might depend on the current values, so a human decides. The
// outcome is part of the mark, so a restart right after the rollback still
// records it as one.
func (r *RemediationReconciler) failVerification(ctx context.Context, fix *v1.FixSuggestion, deployment *appsv1.Deployment, reason string) (ctrl.Result, error) {
	target := fix.Status.Target
	if deployment.Generation != target.Generation {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, fmt.Sprintf(
			"%s; left as it is because someone else changed the Deployment after the approved change (generation %d, now %d); hand it to a human",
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
	outcome := fmt.Sprintf("%s; rolled back to the previous %s", reason, restored)
	if err := (change{Suggestion: fix.Name, UID: fix.UID, Step: stepRolledBack, At: metav1.NewTime(r.now()), Reason: outcome}).mark(updated); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Update(ctx, updated); err != nil {
		if apierrors.IsConflict(err) {
			// A concurrent writer won; re-evaluate against its generation.
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseRolledBack, outcome)
}

func (r *RemediationReconciler) terminal(ctx context.Context, fix *v1.FixSuggestion, phase, message string) error {
	return r.finish(ctx, fix.DeepCopy(), fix, phase, message)
}

// finish is terminal for a fix that already differs from base, its stored state.
func (r *RemediationReconciler) finish(ctx context.Context, base, fix *v1.FixSuggestion, phase, message string) error {
	now := metav1.NewTime(r.now())
	fix.Status.Phase = phase
	fix.Status.Message = message
	fix.Status.CompletedAt = &now
	if err := r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	metrics.RemediationFinished(fix, now.Time)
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

// hasApproved reports whether container has the approved value.
func hasApproved(container corev1.Container, fix *v1.FixSuggestion) bool {
	approval := fix.Status.Approval
	switch {
	case approval == nil:
		return false
	case fix.Spec.Action == "increase_memory":
		return approval.Memory != nil && sameQuantity(memoryOf(container).Limit, approval.Memory.Limit)
	}
	return container.Image == approval.Image
}

// applyApproved sets the approved value on container.
func applyApproved(container *corev1.Container, fix *v1.FixSuggestion) {
	if fix.Spec.Action == "increase_memory" {
		approved := *fix.Status.Approval.Memory
		// A template without a memory request keeps relying on the API server
		// defaulting it to the limit, so the request still scales with it.
		if memoryOf(*container).Request == "" {
			approved.Request = ""
		}
		setMemory(container, approved)
		return
	}
	container.Image = fix.Status.Approval.Image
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
// The selector only narrows the search, so that a check does not copy every Pod
// of the namespace out of the cache. Ownership decides.
func deploymentPods(ctx context.Context, c client.Reader, deployment *appsv1.Deployment) ([]corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return nil, err
	}
	candidates := []client.ListOption{client.InNamespace(deployment.Namespace), client.MatchingLabelsSelector{Selector: selector}}
	replicaSets := replicaSetMetadataList()
	if err := c.List(ctx, replicaSets, candidates...); err != nil {
		return nil, err
	}
	owned := map[string]bool{}
	for _, rs := range replicaSets.Items {
		if ref := metav1.GetControllerOf(&rs); ref != nil && ref.UID == deployment.UID {
			owned[rs.Name] = true
		}
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, candidates...); err != nil {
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
