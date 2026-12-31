package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	v1 "ai-operator/api/v1"
	"ai-operator/internal/memory"
	"ai-operator/internal/metrics"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type SuggestionPage struct {
	Items    []v1.FixSuggestion `json:"items"`
	Continue string             `json:"continue,omitempty"`
}

func ListSuggestionsHandler(reader client.Reader, namespace string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if namespace == "" {
			http.Error(w, "namespace is not configured", http.StatusServiceUnavailable)
			return
		}
		if requested := r.URL.Query().Get("namespace"); requested != "" && requested != namespace {
			http.Error(w, "namespace is outside this operator's scope", http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		list := &v1.FixSuggestionList{}
		if err := reader.List(ctx, list, client.InNamespace(namespace), client.Limit(100), client.Continue(r.URL.Query().Get("continue"))); err != nil {
			switch {
			case apierrors.IsResourceExpired(err), apierrors.IsGone(err):
				http.Error(w, "continuation token expired; restart listing", http.StatusGone)
			case apierrors.IsBadRequest(err):
				http.Error(w, "invalid continuation token", http.StatusBadRequest)
			default:
				http.Error(w, "suggestions are temporarily unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		if list.Items == nil {
			list.Items = []v1.FixSuggestion{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(SuggestionPage{Items: list.Items, Continue: list.Continue})
	}
}

// ApproveHandler moves a Proposed suggestion to Approved, recording the
// human-supplied parameter (e.g. the verified image reference) the
// RemediationReconciler is authorized to apply. The operator never invents
// this value itself. Approval is only accepted from Proposed to avoid
// racing a suggestion that another reviewer already decided on, or one a
// controller has already started acting on.
func ApproveHandler(writer client.Client, namespace string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := r.PathValue("name")
		if name == "" {
			http.Error(w, "missing suggestion name", http.StatusBadRequest)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		image := strings.TrimSpace(r.FormValue("image"))
		approvedBy := strings.TrimSpace(r.FormValue("approvedBy"))
		if approvedBy == "" {
			approvedBy = "web-ui"
		}

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		fix := &v1.FixSuggestion{}
		if err := writer.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, fix); err != nil {
			if apierrors.IsNotFound(err) {
				http.Error(w, "suggestion not found", http.StatusNotFound)
				return
			}
			http.Error(w, "suggestion is temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if fix.Status.Phase != v1.PhaseProposed {
			http.Error(w, fmt.Sprintf("suggestion is %q, not Proposed; it cannot be approved", fix.Status.Phase), http.StatusConflict)
			return
		}
		if fix.Spec.Action == "fix_image" && image == "" {
			http.Error(w, "an approved image reference is required for the fix_image action", http.StatusBadRequest)
			return
		}
		var approvedMemory *v1.MemoryResources
		if fix.Spec.Action == "increase_memory" {
			var status int
			var err error
			if approvedMemory, status, err = approveMemory(ctx, writer, fix, strings.TrimSpace(r.FormValue("memoryLimit"))); err != nil {
				http.Error(w, err.Error(), status)
				return
			}
		}
		base := fix.DeepCopy()
		now := metav1.Now()
		fix.Status.Phase = v1.PhaseApproved
		fix.Status.Message = "approved by " + approvedBy
		fix.Status.Approval = &v1.ApprovalInfo{Image: image, Memory: approvedMemory, By: approvedBy, At: &now}
		if err := writer.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				http.Error(w, "suggestion changed concurrently; reload and try again", http.StatusConflict)
				return
			}
			http.Error(w, "approval could not be recorded", http.StatusServiceUnavailable)
			return
		}
		metrics.Decided(fix, now.Time)
		http.Redirect(w, r, "/incidents/"+fix.Name, http.StatusSeeOther)
	}
}

// RejectHandler moves a Proposed suggestion to the terminal Rejected phase.
// No controller acts on a rejected suggestion again.
func RejectHandler(writer client.Client, namespace string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := r.PathValue("name")
		if name == "" {
			http.Error(w, "missing suggestion name", http.StatusBadRequest)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		reason := strings.TrimSpace(r.FormValue("reason"))
		if reason == "" {
			reason = "no reason given"
		}

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		fix := &v1.FixSuggestion{}
		if err := writer.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, fix); err != nil {
			if apierrors.IsNotFound(err) {
				http.Error(w, "suggestion not found", http.StatusNotFound)
				return
			}
			http.Error(w, "suggestion is temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if fix.Status.Phase != v1.PhaseProposed {
			http.Error(w, fmt.Sprintf("suggestion is %q, not Proposed; it cannot be rejected", fix.Status.Phase), http.StatusConflict)
			return
		}
		base := fix.DeepCopy()
		now := metav1.Now()
		fix.Status.Phase = v1.PhaseRejected
		fix.Status.CompletedAt = &now
		fix.Status.RejectedReason = reason
		fix.Status.Message = "rejected: " + reason
		if err := writer.Status().Patch(ctx, fix, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				http.Error(w, "suggestion changed concurrently; reload and try again", http.StatusConflict)
				return
			}
			http.Error(w, "rejection could not be recorded", http.StatusServiceUnavailable)
			return
		}
		metrics.Decided(fix, now.Time)
		http.Redirect(w, r, "/incidents/"+fix.Name, http.StatusSeeOther)
	}
}

// approveMemory validates a requested limit against the diagnosed baseline,
// the namespace LimitRanges and ResourceQuotas, and returns the limit plus the
// proportionally scaled request to record on the approval.
func approveMemory(ctx context.Context, reader client.Reader, fix *v1.FixSuggestion, limit string) (*v1.MemoryResources, int, error) {
	if fix.Spec.Memory == nil {
		return nil, http.StatusConflict, fmt.Errorf("this suggestion has no diagnosed memory baseline")
	}
	if limit == "" {
		return nil, http.StatusBadRequest, fmt.Errorf("a memory limit is required for the increase_memory action")
	}
	replicas := int32(1)
	if fix.Spec.Workload.Kind == "Deployment" {
		deployment := &appsv1.Deployment{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: fix.Namespace, Name: fix.Spec.Workload.Name}, deployment); err != nil {
			return nil, http.StatusServiceUnavailable, fmt.Errorf("the Deployment could not be read to size the change")
		}
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
	}
	plan, err := memory.NewPlan(*fix.Spec.Memory, limit, replicas)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	limitRanges := &corev1.LimitRangeList{}
	quotas := &corev1.ResourceQuotaList{}
	if err := reader.List(ctx, limitRanges, client.InNamespace(fix.Namespace)); err != nil {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("LimitRanges could not be read")
	}
	if err := reader.List(ctx, quotas, client.InNamespace(fix.Namespace)); err != nil {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("ResourceQuotas could not be read")
	}
	if err := plan.Validate(limitRanges.Items, quotas.Items); err != nil {
		return nil, http.StatusBadRequest, err
	}
	approved := &v1.MemoryResources{Limit: plan.NewLimit.String()}
	if !plan.NewRequest.IsZero() {
		approved.Request = plan.NewRequest.String()
	}
	return approved, 0, nil
}
