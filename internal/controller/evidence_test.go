package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestEvidenceReadsBoundedCurrentAndPreviousLogs(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.String())
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/events"):
			if r.URL.Query().Get("fieldSelector") != "involvedObject.uid=pod-1" {
				t.Error("events were not scoped to the Pod UID")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}})
		case strings.HasSuffix(r.URL.Path, "/log"):
			if r.URL.Query().Get("container") != "app" || r.URL.Query().Get("limitBytes") != "8192" {
				t.Error("log request is not bounded/container-specific")
			}
			// Flush several chunks to exercise the old single-Read truncation bug.
			for i := 0; i < 10; i++ {
				_, _ = fmt.Fprint(w, strings.Repeat("x", 1024))
				w.(http.Flusher).Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	pod := failingPod()
	pod.Status.ContainerStatuses[0].RestartCount = 1
	evidence := (&KubernetesCollector{Client: c}).Collect(context.Background(), pod, "app")
	if len(evidence.Warnings) != 0 {
		t.Fatalf("unexpected collection warnings: %v", evidence.Warnings)
	}
	if strings.Count(evidence.Logs, "x") != 2*int(maxLogBytes) {
		t.Fatalf("incorrect bounded read length: %d", len(evidence.Logs))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 || !strings.Contains(strings.Join(requests, " "), "previous=true") {
		t.Fatalf("missing evidence requests: %v", requests)
	}
}

func TestUnavailableEvidenceStillProducesWarnings(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "unavailable", http.StatusForbidden) }))
	defer server.Close()
	c, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	evidence := (&KubernetesCollector{Client: c}).Collect(context.Background(), failingPod(), "app")
	if len(evidence.Warnings) != 2 || evidence.Logs != "" || evidence.Events != "" {
		t.Fatalf("unexpected partial evidence: %+v", evidence)
	}
}
