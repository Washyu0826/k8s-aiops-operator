package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestDiagnoserFromEnvSelectsProvider(t *testing.T) {
	cases := []struct {
		name         string
		env          map[string]string
		wantProvider string // empty: rules only
		wantModel    string
		wantThinking bool
	}{
		{"no key means rules only", nil, "", "", false},
		{"settings without any key mean rules only", map[string]string{"LLM_MODEL": "m"}, "", "", false},
		{"zhipu key alone", map[string]string{"ZHIPU_API_KEY": "k"}, "zhipu", Zhipu.DefaultModel, false},
		{"qwen key alone", map[string]string{"DASHSCOPE_API_KEY": "k"}, "qwen", Qwen.DefaultModel, false},
		{"both keys, explicit choice", map[string]string{"ZHIPU_API_KEY": "z", "DASHSCOPE_API_KEY": "k", "LLM_PROVIDER": "qwen"}, "qwen", Qwen.DefaultModel, false},
		{"model and thinking", map[string]string{"ZHIPU_API_KEY": "k", "LLM_MODEL": "glm-5.4", "LLM_THINKING": "on"}, "zhipu", "glm-5.4", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DiagnoserFromEnv(env(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantProvider == "" {
				if got != nil {
					t.Fatalf("got provider %q, want rules only", got.Provider.Name)
				}
				return
			}
			if got == nil {
				t.Fatal("got rules only, want a diagnoser")
			}
			if got.Provider.Name != tc.wantProvider || got.Model != tc.wantModel || got.Thinking != tc.wantThinking {
				t.Fatalf("provider=%q model=%q thinking=%v", got.Provider.Name, got.Model, got.Thinking)
			}
			if want := tc.env[got.Provider.KeyEnv]; got.APIKey != want {
				t.Fatal("the key of another provider was used")
			}
		})
	}
}

func TestDiagnoserFromEnvRejectsContradictions(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"both keys, no choice":       {map[string]string{"ZHIPU_API_KEY": "secret-z", "DASHSCOPE_API_KEY": "secret-q"}, "choose one with LLM_PROVIDER"},
		"provider without its key":   {map[string]string{"ZHIPU_API_KEY": "secret-z", "LLM_PROVIDER": "qwen"}, "DASHSCOPE_API_KEY is not set"},
		"unknown provider":           {map[string]string{"ZHIPU_API_KEY": "secret-z", "LLM_PROVIDER": "other"}, "must be one of zhipu, qwen"},
		"plain http endpoint":        {map[string]string{"DASHSCOPE_API_KEY": "secret-q", "LLM_ENDPOINT": "http://example.com/v1"}, "must be an https URL"},
		"unrecognized thinking mode": {map[string]string{"DASHSCOPE_API_KEY": "secret-q", "LLM_THINKING": "auto"}, "must be on or off"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := DiagnoserFromEnv(env(tc.env))
			if err == nil || got != nil {
				t.Fatalf("got diagnoser=%v err=%v, want an error", got != nil, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secret-") {
				t.Fatalf("error leaks an API key: %q", err)
			}
		})
	}
}

// Both vendors reason by default, so the request must always say which mode it wants.
func TestDiagnoseSendsProviderThinkingField(t *testing.T) {
	cases := []struct {
		name     string
		provider Provider
		thinking bool
		field    string
		want     any
		tokens   float64
	}{
		{"zhipu off", Zhipu, false, "thinking", map[string]any{"type": "disabled"}, maxAnswerTokens},
		{"zhipu on", Zhipu, true, "thinking", map[string]any{"type": "enabled"}, maxThinkingTokens},
		{"qwen off", Qwen, false, "enable_thinking", false, maxAnswerTokens},
		{"qwen on", Qwen, true, "enable_thinking", true, maxThinkingTokens},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seen string
			srv := fakeModel(t, answer("app_missing_env", missingToken), http.StatusOK, &seen)
			defer srv.Close()

			d := &Diagnoser{Provider: tc.provider, APIKey: "test-key", Model: tc.provider.DefaultModel, Endpoint: srv.URL, Thinking: tc.thinking}
			if got := d.Diagnose(context.Background(), crashInput()); got.Outcome != OutcomeAnswered {
				t.Fatalf("unexpected diagnosis: %+v", got)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(seen), &body); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(body[tc.field], tc.want) {
				t.Fatalf("%s=%v, want %v", tc.field, body[tc.field], tc.want)
			}
			if body["max_tokens"] != tc.tokens || body["model"] != tc.provider.DefaultModel {
				t.Fatalf("max_tokens=%v model=%v", body["max_tokens"], body["model"])
			}
		})
	}
}

func TestDiagnoseReportsTruncatedOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"","reasoning_content":"secret-echo"}}],"usage":{"completion_tokens":600}}`))
	}))
	defer srv.Close()

	got := (&Diagnoser{Provider: Qwen, APIKey: "test-key", Model: "m", Endpoint: srv.URL}).Diagnose(context.Background(), crashInput())
	if got.Outcome != OutcomeFailed || got.Message != "model output was cut off at the token limit" || got.OutputTokens != 600 {
		t.Fatalf("unexpected diagnosis: %+v", got)
	}
}

func TestDiagnoseNamesTransportFailures(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()
	malformed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = conn.Write([]byte("secret-echo\r\n\r\n"))
		_ = conn.Close()
	}))
	defer malformed.Close()

	cases := map[string]struct {
		endpoint, want string
		limit          time.Duration
	}{
		"timeout":     {slow.URL, "model request failed: timeout", time.Second},
		"certificate": {untrusted.URL, "model request failed: TLS certificate not trusted", time.Minute},
		"malformed":   {malformed.URL, "model request failed", time.Minute},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.limit)
			defer cancel()
			got := (&Diagnoser{Provider: Qwen, APIKey: "test-key", Model: "m", Endpoint: tc.endpoint}).Diagnose(ctx, crashInput())
			if got.Outcome != OutcomeFailed || got.Message != tc.want {
				t.Fatalf("got %+v, want %q", got, tc.want)
			}
		})
	}
}
