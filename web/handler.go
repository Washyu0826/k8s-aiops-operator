package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"

	v1 "ai-operator/api/v1"
	"ai-operator/internal/memory"
	"ai-operator/internal/metrics"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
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

// indexTemplate renders a minimal review workbench: evidence, phase, and an
// approve/reject form for suggestions still awaiting a human decision. It is
// intentionally dependency-free (no JS framework) so it also works over a
// plain kubectl port-forward.
var indexTemplate = template.Must(template.New("index").Funcs(template.FuncMap{
	"suggestedMemory": func(m *v1.MemoryResources) string {
		if m == nil {
			return ""
		}
		limit, err := resource.ParseQuantity(m.Limit)
		if err != nil {
			return ""
		}
		suggested := memory.Suggested(limit)
		return suggested.String()
	},
}).Parse(`<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>ai-operator suggestions</title>
<style>
body { font-family: system-ui, sans-serif; margin: 2rem; color: #1a1a1a; }
table { border-collapse: collapse; width: 100%; }
th, td { border: 1px solid #ccc; padding: 6px 10px; text-align: left; vertical-align: top; }
tr.phase-Failed { background: #fdecea; }
tr.phase-Resolved { background: #eaf7ea; }
tr.phase-Verifying, tr.phase-Executing { background: #fff8e1; }
tr.phase-Rejected, tr.phase-Obsolete { background: #f0f0f0; color: #777; }
tr.phase-RolledBack { background: #fdf3e1; }
.warn { color: #a61b1b; }
form { margin: 0 0 4px 0; }
input[type=text] { width: 15rem; }
small { color: #666; }
</style>
</head>
<body>
<h1>Fix suggestions &mdash; namespace {{.Namespace}}</h1>
<p>Read-only diagnosis until a human approves an action. Approving records the exact parameter (e.g. image) the operator is authorized to apply.</p>
<table>
<tr><th>Workload / Container</th><th>Diagnosis</th><th>Phase</th><th>Status message</th><th>Evidence</th><th>Decision</th></tr>
{{range .Items}}
<tr class="phase-{{.Status.Phase}}">
  <td>{{if .Spec.Workload.Kind}}{{.Spec.Workload.Kind}}/{{.Spec.Workload.Name}}{{else}}{{.Spec.PodName}}{{end}}<br>
    <small>{{.Spec.ContainerName}}{{if .Status.Occurrences}} &middot; {{.Status.Occurrences}} Pod(s){{end}}</small>
    {{if .Spec.CausedBy}}<br><small class="warn">Follows approved change {{.Spec.CausedBy}}: the previous fix did not work.</small>{{end}}
    {{if .Status.AffectedPods}}<details><summary><small>affected Pods</small></summary><ul>{{range .Status.AffectedPods}}<li>{{.Name}} &middot; {{.Restarts}} restart(s)</li>{{end}}</ul></details>{{end}}</td>
  <td>{{.Spec.Problem}}<br><small>{{.Spec.Reason}} &middot; action: {{.Spec.Action}}</small>
    {{with .Status.Diagnosis}}{{if .RootCause}}<br><strong>Likely cause: {{.RootCause}}</strong> &mdash; {{.Summary}}
      <ul>{{range .Quotes}}<li><code>{{.}}</code></li>{{end}}</ul>
      <small>Next check: {{.NextCheck}}<br>Explained by {{.Provider}}/{{.Model}}. The quotes were found in the Pod's output; the conclusion is the model's.</small>
    {{else}}<br><small>No model explanation ({{.Outcome}}): {{.Message}}</small>{{end}}{{end}}</td>
  <td>{{if .Status.Phase}}{{.Status.Phase}}{{else}}Detected{{end}}</td>
  <td>{{.Status.Message}}</td>
  <td><details><summary>{{len .Spec.Evidence}} item(s)</summary><ul>{{range .Spec.Evidence}}<li>{{.}}</li>{{end}}</ul></details></td>
  <td>
  {{if eq .Status.Phase "Proposed"}}
    <form method="post" action="/suggestions/{{.Name}}/approve">
      {{if eq .Spec.Action "fix_image"}}<input type="text" name="image" placeholder="verified image reference" required>{{end}}
      {{if and (eq .Spec.Action "increase_memory") .Spec.Memory}}<input type="text" name="memoryLimit" value="{{suggestedMemory .Spec.Memory}}" required>
        <br><small>current limit {{.Spec.Memory.Limit}}; allowed 1.25x&ndash;2x; the request scales with it</small><br>{{end}}
      <input type="text" name="approvedBy" placeholder="your name">
      <button type="submit">Approve</button>
    </form>
    <form method="post" action="/suggestions/{{.Name}}/reject">
      <input type="text" name="reason" placeholder="reason (optional)">
      <button type="submit">Reject</button>
    </form>
  {{else}}
    <em>&mdash;</em>
  {{end}}
  </td>
</tr>
{{else}}
<tr><td colspan="6">No suggestions yet.</td></tr>
{{end}}
</table>
</body>
</html>`))

func IndexHandler(reader client.Reader, namespace string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		list := &v1.FixSuggestionList{}
		if err := reader.List(ctx, list, client.InNamespace(namespace), client.Limit(200)); err != nil {
			http.Error(w, "suggestions are temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		sort.Slice(list.Items, func(i, j int) bool {
			return list.Items[i].CreationTimestamp.After(list.Items[j].CreationTimestamp.Time)
		})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		data := struct {
			Namespace string
			Items     []v1.FixSuggestion
		}{Namespace: namespace, Items: list.Items}
		_ = indexTemplate.Execute(w, data)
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
		http.Redirect(w, r, "/", http.StatusSeeOther)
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
		http.Redirect(w, r, "/", http.StatusSeeOther)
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
