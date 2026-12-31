package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	v1 "ai-operator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func TestSuggestionsAreScopedAndReadOnly(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1.FixSuggestion{ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: "default"}},
		&v1.FixSuggestion{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "other"}},
	).Build()
	handler := ListSuggestionsHandler(c, "default")
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/suggestions", http.StatusOK},
		{http.MethodGet, "/suggestions?namespace=other", http.StatusForbidden},
		{http.MethodPost, "/suggestions", http.StatusMethodNotAllowed},
	} {
		recorder := httptest.NewRecorder()
		handler(recorder, httptest.NewRequest(tc.method, tc.path, nil))
		if recorder.Code != tc.status {
			t.Fatalf("%s %s: got %d", tc.method, tc.path, recorder.Code)
		}
		if tc.status == http.StatusOK {
			var page SuggestionPage
			if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			if len(page.Items) != 1 || page.Items[0].Name != "own" {
				t.Fatalf("namespace leak: %+v", page)
			}
		}
	}
}

type inspectingReader struct {
	client.Reader
	t      *testing.T
	called bool
}

func (r *inspectingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.called = true
	options := &client.ListOptions{}
	for _, opt := range opts {
		opt.ApplyToList(options)
	}
	if options.Namespace != "default" || options.Limit != 100 || options.Continue != "page-2" {
		r.t.Fatalf("unexpected list options: %+v", options)
	}
	if ctx.Err() != context.Canceled {
		r.t.Fatal("request cancellation was not propagated")
	}
	return ctx.Err()
}

func writerClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1.FixSuggestion{}).
		WithObjects(objects...).Build()
}

func proposedSuggestion(action string) *v1.FixSuggestion {
	return &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-1", Namespace: "default"},
		Spec:       v1.FixSuggestionSpec{Action: action},
		Status:     v1.FixSuggestionStatus{Phase: v1.PhaseProposed},
	}
}

func withPathValue(r *http.Request, key, value string) *http.Request {
	r.SetPathValue(key, value)
	return r
}

func TestApproveRequiresImageForFixImageAction(t *testing.T) {
	c := writerClient(t, proposedSuggestion("fix_image"))
	handler := ApproveHandler(c, "default")
	form := url.Values{"approvedBy": {"tester"}}
	req := withPathValue(httptest.NewRequest(http.MethodPost, "/suggestions/fix-1/approve", strings.NewReader(form.Encode())), "name", "fix-1")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without an image, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestApproveMovesProposedToApprovedWithRecordedImage(t *testing.T) {
	c := writerClient(t, proposedSuggestion("fix_image"))
	handler := ApproveHandler(c, "default")
	form := url.Values{"image": {"registry.example/good:v1"}, "approvedBy": {"tester"}}
	req := withPathValue(httptest.NewRequest(http.MethodPost, "/suggestions/fix-1/approve", strings.NewReader(form.Encode())), "name", "fix-1")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler(recorder, req)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("expected a redirect, got %d: %s", recorder.Code, recorder.Body.String())
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "fix-1"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseApproved || got.Status.Approval == nil || got.Status.Approval.Image != "registry.example/good:v1" || got.Status.Approval.By != "tester" {
		t.Fatalf("unexpected status after approval: %+v", got.Status)
	}
}

func TestApproveRejectsNonProposedSuggestions(t *testing.T) {
	fix := proposedSuggestion("fix_image")
	fix.Status.Phase = v1.PhaseVerifying
	c := writerClient(t, fix)
	handler := ApproveHandler(c, "default")
	form := url.Values{"image": {"registry.example/good:v1"}}
	req := withPathValue(httptest.NewRequest(http.MethodPost, "/suggestions/fix-1/approve", strings.NewReader(form.Encode())), "name", "fix-1")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler(recorder, req)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("expected 409 for a non-Proposed suggestion, got %d", recorder.Code)
	}
}

func TestRejectMovesProposedToRejected(t *testing.T) {
	c := writerClient(t, proposedSuggestion("fix_image"))
	handler := RejectHandler(c, "default")
	form := url.Values{"reason": {"needs more investigation"}}
	req := withPathValue(httptest.NewRequest(http.MethodPost, "/suggestions/fix-1/reject", strings.NewReader(form.Encode())), "name", "fix-1")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler(recorder, req)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("expected a redirect, got %d: %s", recorder.Code, recorder.Body.String())
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "fix-1"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseRejected || got.Status.RejectedReason != "needs more investigation" || got.Status.CompletedAt == nil {
		t.Fatalf("unexpected status after rejection: %+v", got.Status)
	}
}

func TestOnlyRecordedDecisionsAreCounted(t *testing.T) {
	count := func(decision string) float64 {
		t.Helper()
		families, err := ctrlmetrics.Registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			for _, m := range family.Metric {
				if family.GetName() == "ai_operator_decisions_total" && m.Label[0].GetValue() == "fix_image" && m.Label[1].GetValue() == decision {
					return m.Counter.GetValue()
				}
			}
		}
		t.Fatalf("no series for %s", decision)
		return 0
	}
	post := func(handler http.HandlerFunc, form url.Values) {
		req := withPathValue(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode())), "name", "fix-1")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		handler(httptest.NewRecorder(), req)
	}
	approved, rejected := count("approved"), count("rejected")
	c := writerClient(t, proposedSuggestion("fix_image"))
	post(ApproveHandler(c, "default"), url.Values{})
	post(ApproveHandler(c, "default"), url.Values{"image": {"registry.example/good:v1"}})
	post(ApproveHandler(c, "default"), url.Values{"image": {"registry.example/good:v1"}})
	post(RejectHandler(c, "default"), url.Values{})
	post(RejectHandler(writerClient(t, proposedSuggestion("fix_image")), "default"), url.Values{})
	if a, r := count("approved")-approved, count("rejected")-rejected; a != 1 || r != 1 {
		t.Fatalf("expected one approval and one rejection, counted %v and %v", a, r)
	}
}

func TestIndexHandlerRendersEvidenceAndApprovalForm(t *testing.T) {
	c := writerClient(t, &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-1", Namespace: "default"},
		Spec:       v1.FixSuggestionSpec{PodName: "web-pod", ContainerName: "app", Problem: "bad image", Action: "fix_image", Evidence: []string{"observed reason: ImagePullFailure"}},
		Status:     v1.FixSuggestionStatus{Phase: v1.PhaseProposed},
	})
	handler := IndexHandler(c, "default")
	recorder := httptest.NewRecorder()
	handler(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{"web-pod", "observed reason: ImagePullFailure", "/suggestions/fix-1/approve", "/suggestions/fix-1/reject"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected page to contain %q, got:\n%s", want, body)
		}
	}
}

// Model output is derived from container logs, which an attacker may control.
func TestIndexShowsDiagnosisEscaped(t *testing.T) {
	c := writerClient(t, &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-1", Namespace: "default"},
		Spec:       v1.FixSuggestionSpec{PodName: "web-pod", Action: "investigate"},
		Status: v1.FixSuggestionStatus{Phase: v1.PhaseProposed, Diagnosis: &v1.Diagnosis{
			Outcome: "Answered", RootCause: "app_missing_env", Summary: "<script>alert(1)</script>",
			Quotes: []string{"API_TOKEN must be configured"}, Provider: "qwen", Model: "m",
		}},
	})
	recorder := httptest.NewRecorder()
	IndexHandler(c, "default")(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	body := recorder.Body.String()
	if strings.Contains(body, "<script>") {
		t.Fatal("model output was rendered as HTML")
	}
	for _, want := range []string{"Likely cause: app_missing_env", "API_TOKEN must be configured", "qwen/m"} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %q", want)
		}
	}
}

func TestPaginationAndRequestCancellation(t *testing.T) {
	reader := &inspectingReader{t: t}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/suggestions?continue=page-2", nil).WithContext(ctx)
	ListSuggestionsHandler(reader, "default")(recorder, request)
	if !reader.called || recorder.Code != http.StatusServiceUnavailable {
		t.Fatal("unexpected cancellation response")
	}
}

func memorySuggestion() *v1.FixSuggestion {
	fix := proposedSuggestion("increase_memory")
	fix.Spec.Workload = v1.WorkloadRef{Kind: "Deployment", Name: "web", UID: "deploy-1"}
	fix.Spec.Memory = &v1.MemoryResources{Limit: "32Mi", Request: "16Mi"}
	return fix
}

func memoryDeployment(replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "deploy-1"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
	}
}

func postMemoryApproval(t *testing.T, c client.Client, limit string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"memoryLimit": {limit}, "approvedBy": {"tester"}}
	req := withPathValue(httptest.NewRequest(http.MethodPost, "/suggestions/fix-1/approve", strings.NewReader(form.Encode())), "name", "fix-1")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	ApproveHandler(c, "default")(recorder, req)
	return recorder
}

func TestApproveMemoryRecordsLimitAndScaledRequest(t *testing.T) {
	c := writerClient(t, memorySuggestion(), memoryDeployment(2))
	if rec := postMemoryApproval(t, c, "48Mi"); rec.Code != http.StatusSeeOther {
		t.Fatalf("approve returned %d: %s", rec.Code, rec.Body.String())
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "fix-1"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseApproved || got.Status.Approval.Memory == nil ||
		got.Status.Approval.Memory.Limit != "48Mi" || got.Status.Approval.Memory.Request != "24Mi" {
		t.Fatalf("unexpected approval: %+v", got.Status.Approval)
	}
}

func TestApproveMemoryRejectsValuesOutsidePolicy(t *testing.T) {
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: "default"},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse("90Mi")}},
		Status:     corev1.ResourceQuotaStatus{Used: corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse("64Mi")}},
	}
	for name, tc := range map[string]struct {
		limit string
		extra []client.Object
		want  string
	}{
		"missing":       {limit: "", want: "required"},
		"too small":     {limit: "36Mi", want: "between 1.25x and 2x"},
		"too large":     {limit: "128Mi", want: "between 1.25x and 2x"},
		"not quantity":  {limit: "a lot", want: "not a memory quantity"},
		"over quota x2": {limit: "48Mi", extra: []client.Object{quota}, want: "ResourceQuota team"},
	} {
		t.Run(name, func(t *testing.T) {
			c := writerClient(t, append([]client.Object{memorySuggestion(), memoryDeployment(2)}, tc.extra...)...)
			rec := postMemoryApproval(t, c, tc.limit)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("got %d %q, want 400 mentioning %q", rec.Code, rec.Body.String(), tc.want)
			}
			got := &v1.FixSuggestion{}
			if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "fix-1"}, got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != v1.PhaseProposed {
				t.Fatalf("a rejected value changed the phase to %s", got.Status.Phase)
			}
		})
	}
}

func TestIndexPrefillsSuggestedMemory(t *testing.T) {
	c := writerClient(t, memorySuggestion())
	rec := httptest.NewRecorder()
	IndexHandler(c, "default")(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rec.Body.String(), `name="memoryLimit" value="48Mi"`) {
		t.Fatalf("expected a 48Mi pre-filled limit, body:\n%s", rec.Body.String())
	}
}
