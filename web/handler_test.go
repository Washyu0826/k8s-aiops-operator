package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
