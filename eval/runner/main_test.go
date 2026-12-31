package main

import (
	"strings"
	"testing"

	v1 "ai-operator/api/v1"
)

func TestSummarizeDiagnosesSeparatesWrongFromMissing(t *testing.T) {
	crash := func(id, want, got, outcome string, unverified int32) result {
		return result{
			expectation: expectation{ID: id, Detected: true, FailureReason: "CrashLoopBackOff", RootCause: want},
			Model:       "qwen/m",
			Diagnosis:   &v1.Diagnosis{Outcome: outcome, RootCause: got, UnverifiedQuotes: unverified, InputTokens: 100, OutputTokens: 10, LatencyMillis: 900, Attempts: 1},
		}
	}
	missing := crash("d", "app_bad_command", "", "", 0)
	missing.Diagnosis = nil
	got := summarizeDiagnoses([]result{
		crash("a", "app_missing_env", "app_missing_env", "Answered", 1),
		crash("b", "app_bad_command", "app_exits_error", "Answered", 0),
		crash("c", "app_exits_error", "", "Rejected", 2),
		missing,
		{expectation: expectation{ID: "oom", Detected: true, FailureReason: "OOMKilled", RootCause: "memory_limit_too_low"}, Model: "qwen/m"},
	})
	want := "Root cause by qwen/m on 4 crash cases: 1 correct, 1 wrong, 2 without an answer; 3 quotes not found in the evidence; 300 input and 30 output tokens; median latency 900 ms."
	if !strings.Contains(got, want) {
		t.Fatalf("got:\n%s\nwant line:\n%s", got, want)
	}
}

func TestSummarizeRulesOnlyRunHasNoModelSection(t *testing.T) {
	rules := result{expectation: expectation{ID: "a", Detected: true, FailureReason: "Error", RootCause: "app_exits_error"}}
	if got := summarizeDiagnoses([]result{rules}); got != "" {
		t.Fatalf("unexpected section: %q", got)
	}
}
