package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const missingToken = "API_TOKEN must be configured"

func crashInput() Input {
	return Input{Reason: "CrashLoopBackOff", Events: "[BackOff] Back-off restarting failed container app\n", Logs: "[previous=true]\n" + missingToken + "\n"}
}

func answer(rootCause string, quotes ...string) string {
	raw, _ := json.Marshal(map[string]any{
		"root_cause": rootCause, "summary": "API_TOKEN is not set.", "next_check": "Check the container's environment.", "quotes": quotes,
	})
	return string(raw)
}

// fakeModel serves one canned answer and records the prompt it was sent.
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
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 321, "completion_tokens": 45},
		})
	}))
}

func diagnoseWith(t *testing.T, content string, input Input) Diagnosis {
	t.Helper()
	srv := fakeModel(t, content, http.StatusOK, nil)
	defer srv.Close()
	return (&Diagnoser{Provider: Qwen, APIKey: "test-key", Model: "m", Endpoint: srv.URL}).Diagnose(context.Background(), input)
}

func TestDiagnoseNamesCauseWithVerifiedQuote(t *testing.T) {
	got := diagnoseWith(t, "```json\n"+answer("app_missing_env", missingToken, "a line nobody printed")+"\n```", crashInput())
	if got.Outcome != OutcomeAnswered || got.RootCause != "app_missing_env" {
		t.Fatalf("unexpected diagnosis: %+v", got)
	}
	if len(got.Quotes) != 1 || got.Quotes[0] != missingToken || got.UnverifiedQuotes != 1 {
		t.Fatalf("quotes=%q unverified=%d", got.Quotes, got.UnverifiedQuotes)
	}
	if got.InputTokens != 321 || got.OutputTokens != 45 || got.Latency <= 0 {
		t.Fatalf("usage was not recorded: %+v", got)
	}
}

func TestDiagnoseRejectsAnswersItCannotVerify(t *testing.T) {
	cases := map[string]string{
		"fabricated quote":     answer("app_missing_env", "DATABASE_URL is not set anywhere"),
		"altered case":         answer("app_missing_env", "api_token must be configured"),
		"trivially short":      answer("app_missing_env", "API_TOKEN", "must be"),
		"no quote":             answer("app_missing_env"),
		"back-off as evidence": answer("app_exits_error", "Back-off restarting failed container"),
		"collector's header":   answer("app_exits_error", "[previous=true]"),
		"cause not on list":    answer("delete_the_pod", missingToken),
		"not JSON":             "The token is missing.",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			got := diagnoseWith(t, content, crashInput())
			if got.Outcome != OutcomeRejected || got.RootCause != "" || got.Summary != "" || len(got.Quotes) != 0 {
				t.Fatalf("answer was not rejected: %+v", got)
			}
			if got.InputTokens != 321 {
				t.Fatal("a rejected call was still billed and must be counted")
			}
		})
	}
}

func TestDiagnoseAcceptsAbstention(t *testing.T) {
	got := diagnoseWith(t, answer(undetermined), crashInput())
	if got.Outcome != OutcomeUndetermined || got.RootCause != "" {
		t.Fatalf("unexpected diagnosis: %+v", got)
	}
}

func TestDiagnoseSendsOnlyRedactedCausalEvidence(t *testing.T) {
	var seen string
	srv := fakeModel(t, answer("app_exits_error", "login failed for password=[REDACTED]"), http.StatusOK, &seen)
	defer srv.Close()

	got := (&Diagnoser{Provider: Qwen, APIKey: "test-key", Model: "m", Endpoint: srv.URL}).Diagnose(context.Background(), Input{
		Reason:        "Error",
		Events:        "[Pulled] Successfully pulled image\n[Unhealthy] probe failed: token=event-secret\nsecond line of the probe\n[BackOff] Back-off restarting\n",
		Logs:          "[previous=false]\nlogin failed for password=hunter2\n",
		InitContainer: true,
	})
	for _, secret := range []string{"hunter2", "event-secret"} {
		if strings.Contains(seen, secret) {
			t.Fatalf("%q was sent to the model", secret)
		}
	}
	for _, want := range []string{"[Unhealthy] probe failed", "second line of the probe", "login failed for", "Container role: init container"} {
		if !strings.Contains(seen, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	for _, noise := range []string{"Successfully pulled", "Back-off restarting"} {
		if strings.Contains(seen, noise) {
			t.Errorf("prompt contains symptom event %q", noise)
		}
	}
	// A quote is checked against what the model saw, not the original text.
	if got.Outcome != OutcomeAnswered || strings.Contains(got.Quotes[0], "hunter2") {
		t.Fatalf("unexpected diagnosis: %+v", got)
	}
}

func TestDiagnoseWithoutEvidenceMakesNoCall(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()

	got := (&Diagnoser{Provider: Qwen, APIKey: "test-key", Model: "m", Endpoint: srv.URL}).Diagnose(context.Background(),
		Input{Reason: "CrashLoopBackOff", Events: "[BackOff] Back-off restarting failed container\n", Logs: "[previous=true]\n\n"})
	if called || got.Outcome != OutcomeSkipped {
		t.Fatalf("called=%v outcome=%s", called, got.Outcome)
	}
}

func TestDiagnoseFailureDoesNotEchoBody(t *testing.T) {
	srv := fakeModel(t, "secret-echo", http.StatusInternalServerError, nil)
	defer srv.Close()

	got := (&Diagnoser{Provider: Qwen, APIKey: "test-key", Model: "m", Endpoint: srv.URL}).Diagnose(context.Background(), crashInput())
	if got.Outcome != OutcomeFailed || got.Message != "model returned status 500" {
		t.Fatalf("unexpected diagnosis: %+v", got)
	}
	got = (&Diagnoser{Provider: Qwen, Model: "m", Endpoint: srv.URL}).Diagnose(context.Background(), crashInput())
	if got.Outcome != OutcomeFailed || got.Message != "model api key is not configured" {
		t.Fatalf("unexpected diagnosis without a key: %+v", got)
	}
}
