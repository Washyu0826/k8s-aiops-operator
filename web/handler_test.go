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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
