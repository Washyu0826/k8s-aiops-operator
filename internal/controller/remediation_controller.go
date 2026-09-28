package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	verifyTimeout      = 3 * time.Minute
	verifyPollInterval = 5 * time.Second
)

var errNoDeploymentOwner = errors.New("pod is not owned by a ReplicaSet/Deployment")

// RemediationReconciler executes and verifies exactly one approved action per
// FixSuggestion. It only acts on Approved/Executing/Verifying suggestions;
// Proposed, Rejected, Resolved, and Failed are left untouched. Every step
// re-reads live cluster state before mutating anything, so a crash or a
// duplicate reconcile never re-applies a change that already happened.
type RemediationReconciler struct {
	client.Client
	// Now defaults to time.Now; overridable so tests can control deadlines.
	Now func() time.Time
}

func (r *RemediationReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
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

// execute is safe to re-enter at any point: it re-derives the target
// container index and only calls Update when the live image still differs
// from the approved one, so resuming after a crash never double-patches.
func (r *RemediationReconciler) execute(ctx context.Context, fix *v1.FixSuggestion) (ctrl.Result, error) {
	if fix.Spec.Action != "fix_image" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "automated execution only supports the fix_image action in this version; handle manually")
	}
	if fix.Status.Approval == nil || fix.Status.Approval.Image == "" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "no approved image was recorded on this suggestion")
	}

	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: fix.Spec.PodNamespace, Name: fix.Spec.PodName}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseResolved, "the original Pod no longer exists; no action was taken")
		}
		return ctrl.Result{}, err
	}
	if string(pod.UID) != fix.Spec.PodUID {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the Pod identity changed since diagnosis; this suggestion is stale, create a new one")
	}
	if fix.Spec.FailureReason == "" {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the suggestion has no failure code to re-verify against; handle manually")
	}
	if !hasMatchingFailure(pod, fix.Spec.ContainerName, fix.Spec.FailureReason) {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseResolved, "the diagnosed failure is no longer observed; no action was taken")
	}

	deployment, err := resolveOwningDeployment(ctx, r.Client, pod)
	if err != nil {
		if errors.Is(err, errNoDeploymentOwner) {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the Pod is not managed by a Deployment; automated remediation is not supported for this workload kind")
		}
		return ctrl.Result{}, err
	}

	containerIndex := -1
	for i, c := range deployment.Spec.Template.Spec.Containers {
		if c.Name == fix.Spec.ContainerName {
			containerIndex = i
			break
		}
	}
	if containerIndex == -1 {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the target container is no longer present in the workload template")
	}

	if fix.Status.Phase != v1.PhaseExecuting {
		if err := r.transition(ctx, fix, v1.PhaseExecuting, "applying the approved image change"); err != nil {
			return ctrl.Result{}, err
		}
	}

	if deployment.Spec.Template.Spec.Containers[containerIndex].Image != fix.Status.Approval.Image {
		updated := deployment.DeepCopy()
		updated.Spec.Template.Spec.Containers[containerIndex].Image = fix.Status.Approval.Image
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
	deadline := metav1.NewTime(r.now().Add(verifyTimeout))
	fix.Status.Phase = v1.PhaseVerifying
	fix.Status.Applied = true
	fix.Status.AppliedAt = &now
	fix.Status.ExecutedAt = &now
	fix.Status.VerifyDeadline = &deadline
	fix.Status.Message = fmt.Sprintf("image updated on Deployment %s/%s; waiting for the rollout to become ready", deployment.Namespace, deployment.Name)
	fix.Status.Target = &v1.RemediationTarget{
		Kind: "Deployment", Name: deployment.Name, Namespace: deployment.Namespace,
		UID: string(deployment.UID), Generation: deployment.Generation,
	}
	if err := r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: verifyPollInterval}, nil
}

// verify polls the target Deployment's own status rather than trusting that
// the earlier API call succeeded; "the PATCH returned 200" is not "the
// workload recovered".
func (r *RemediationReconciler) verify(ctx context.Context, fix *v1.FixSuggestion) (ctrl.Result, error) {
	if fix.Status.Target == nil {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "no remediation target was recorded; cannot verify")
	}
	deployment := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{Namespace: fix.Status.Target.Namespace, Name: fix.Status.Target.Name}, deployment)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the target Deployment no longer exists")
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	for _, cond := range deployment.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && cond.Status == corev1.ConditionFalse && cond.Reason == "ProgressDeadlineExceeded" {
			return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the rollout exceeded the Deployment's own progress deadline")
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
	if ready {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseResolved,
			fmt.Sprintf("rollout completed; %d/%d replicas ready on the approved image", deployment.Status.ReadyReplicas, desired))
	}

	if fix.Status.VerifyDeadline != nil && r.now().After(fix.Status.VerifyDeadline.Time) {
		return ctrl.Result{}, r.terminal(ctx, fix, v1.PhaseFailed, "the rollout did not become ready before the verification deadline")
	}
	return ctrl.Result{RequeueAfter: verifyPollInterval}, nil
}

func (r *RemediationReconciler) transition(ctx context.Context, fix *v1.FixSuggestion, phase, message string) error {
	base := fix.DeepCopy()
	fix.Status.Phase = phase
	fix.Status.Message = message
	return r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *RemediationReconciler) terminal(ctx context.Context, fix *v1.FixSuggestion, phase, message string) error {
	return r.transition(ctx, fix, phase, message)
}

func hasMatchingFailure(pod *corev1.Pod, container, reason string) bool {
	for _, failure := range DetectFailures(pod) {
		if failure.Reason == reason && (container == "" || failure.Container == container) {
			return true
		}
	}
	return false
}

func resolveOwningDeployment(ctx context.Context, c client.Client, pod *corev1.Pod) (*appsv1.Deployment, error) {
	rsRef := metav1.GetControllerOf(pod)
	if rsRef == nil || rsRef.Kind != "ReplicaSet" {
		return nil, errNoDeploymentOwner
	}
	rs := &appsv1.ReplicaSet{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: rsRef.Name}, rs); err != nil {
		return nil, err
	}
	deployRef := metav1.GetControllerOf(rs)
	if deployRef == nil || deployRef.Kind != "Deployment" {
		return nil, errNoDeploymentOwner
	}
	deployment := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: deployRef.Name}, deployment); err != nil {
		return nil, err
	}
	return deployment, nil
}
