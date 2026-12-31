package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeModel(t *testing.T, content string, status int, seen *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing bearer token")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		if seen != nil {
			*seen = string(raw)
		}
		w.WriteHeader(status)
		payload := map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": content}}}}
		_ = json.NewEncoder(w).Encode(payload)
	}))
}

func TestRefineKeepsActionAndVerifiedCitation(t *testing.T) {
	events := "[Failed] Failed to pull image \"web:1.0.z\": not found"
	content := "```json\n" + `{"problem":"Image tag does not exist","reason":"The tag is missing in the registry.",` +
		`"suggestion":"Confirm the tag exists.","cited_events":["Failed to pull image \"web:1.0.z\": not found"]}` + "\n```"
	srv := fakeModel(t, content, http.StatusOK, nil)
	defer srv.Close()

	base := Diagnose(Input{Reason: "ImagePullFailure", Events: events})
	z := &Refiner{APIKey: "test-key", Model: "m", Endpoint: srv.URL}
	got, err := z.Refine(context.Background(), Input{Reason: "ImagePullFailure", Events: events}, base)
	if err != nil {
		t.Fatalf("Refine: %v", err)
	}
	if got.Action != "fix_image" {
		t.Fatalf("model changed action to %q", got.Action)
	}
	if got.Problem != "Image tag does not exist" {
		t.Fatalf("problem not refined: %q", got.Problem)
	}
}

func TestRefineRejectsUnverifiableCitations(t *testing.T) {
	content := `{"problem":"x","reason":"y","suggestion":"z","cited_events":["something never observed"]}`
	srv := fakeModel(t, content, http.StatusOK, nil)
	defer srv.Close()

	z := &Refiner{APIKey: "test-key", Model: "m", Endpoint: srv.URL}
	base := Diagnose(Input{Reason: "CrashLoopBackOff", Events: "[BackOff] restarting"})
	if _, err := z.Refine(context.Background(), Input{Reason: "CrashLoopBackOff", Events: "[BackOff] restarting"}, base); err == nil {
		t.Fatal("expected an error when no citation can be verified")
	}
}

func TestRefineRejectsTrivialCitations(t *testing.T) {
	events := "[Failed] Failed to pull image \"web:1.0.z\": not found"
	content := `{"problem":"x","reason":"y","suggestion":"z","cited_events":["pull","not found"]}`
	srv := fakeModel(t, content, http.StatusOK, nil)
	defer srv.Close()

	z := &Refiner{APIKey: "test-key", Model: "m", Endpoint: srv.URL}
	in := Input{Reason: "ImagePullFailure", Events: events}
	if _, err := z.Refine(context.Background(), in, Diagnose(in)); err == nil {
		t.Fatal("expected short quotes to be rejected even though they appear in the events")
	}
}

func TestRefineNeverSendsLogs(t *testing.T) {
	var seen string
	srv := fakeModel(t, `{"problem":"p","reason":"r","suggestion":"s","cited_events":["[BackOff] restarting"]}`, http.StatusOK, &seen)
	defer srv.Close()

	z := &Refiner{APIKey: "test-key", Model: "m", Endpoint: srv.URL}
	in := Input{Reason: "CrashLoopBackOff", Events: "[BackOff] restarting", Logs: "password=hunter2"}
	if _, err := z.Refine(context.Background(), in, Diagnose(in)); err != nil {
		t.Fatalf("Refine: %v", err)
	}
	if strings.Contains(seen, "hunter2") {
		t.Fatal("container logs were sent to the model")
	}
}

func TestRefineFailureDoesNotEchoBody(t *testing.T) {
	srv := fakeModel(t, "secret-echo", http.StatusInternalServerError, nil)
	defer srv.Close()

	z := &Refiner{APIKey: "test-key", Model: "m", Endpoint: srv.URL}
	_, err := z.Refine(context.Background(), Input{Reason: "CrashLoopBackOff", Events: "e"}, Diagnose(Input{Reason: "CrashLoopBackOff"}))
	if err == nil || strings.Contains(err.Error(), "secret-echo") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRefineRequiresAPIKey(t *testing.T) {
	z := &Refiner{Model: "m"}
	if _, err := z.Refine(context.Background(), Input{}, Advice{}); err == nil {
		t.Fatal("expected an error without an API key")
	}
}
