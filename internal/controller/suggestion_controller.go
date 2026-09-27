package controller

import (
	"context"

	v1 "ai-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type SuggestionReconciler struct {
	client.Client
}

func (r *SuggestionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	fix := &v1.FixSuggestion{}
	if err := r.Get(ctx, req.NamespacedName, fix); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !fix.DeletionTimestamp.IsZero() || fix.Labels[ManagedByLabel] != ManagedByValue || fix.Status.Phase != "" {
		return ctrl.Result{}, nil
	}
	base := fix.DeepCopy()
	now := metav1.Now()
	fix.Status.Phase = "Proposed"
	fix.Status.DiagnosedAt = &now
	fix.Status.ObservedGeneration = fix.Generation
	fix.Status.Applied = false
	fix.Status.Message = "Advisory mode: no workload changes were made. Review the evidence before acting."
	meta.SetStatusCondition(&fix.Status.Conditions, metav1.Condition{
		Type: "ReadyForReview", Status: metav1.ConditionTrue,
		Reason: "RuleBasedDiagnosis", ObservedGeneration: fix.Generation,
		Message: "A rule-based suggestion is available; root cause may require further investigation.",
	})
	return ctrl.Result{}, r.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}
