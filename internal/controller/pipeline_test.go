package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	v1 "ai-operator/api/v1"
	"ai-operator/web"

	appsv1 "k8s.io/api/apps/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Drives the real hand-offs between stages instead of a hand-built suggestion:
// a fixture can agree with the reader while disagreeing with the writer.
func TestDetectedFailureIsRemediatedAfterApproval(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 2, "registry.invalid/bad:missing")
	rs := replicaSetFixture("default", "web-rs", "web", "deploy-1")
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull")
	c := testClient(t, deployment, rs, pod)

	if _, err := (&PodReconciler{Client: c, Collector: &countingCollector{}}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)}); err != nil {
		t.Fatal(err)
	}
	list := &v1.FixSuggestionList{}
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected one suggestion, got %d", len(list.Items))
	}
	key := client.ObjectKeyFromObject(&list.Items[0])
	if _, err := (&SuggestionReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /suggestions/{name}/approve", web.ApproveHandler(c, "default"))
	form := url.Values{"image": {"registry.example/good:v1"}, "approvedBy": {"tester"}}
	req := httptest.NewRequest(http.MethodPost, "/suggestions/"+key.Name+"/approve", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("approve returned %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := (&RemediationReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("expected Verifying after approval, got %s: %s", got.Status.Phase, got.Status.Message)
	}
	updated := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), updated); err != nil {
		t.Fatal(err)
	}
	if image := updated.Spec.Template.Spec.Containers[0].Image; image != "registry.example/good:v1" {
		t.Fatalf("Deployment image was not patched: %s", image)
	}
}
