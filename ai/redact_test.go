package ai

import (
	"strings"
	"testing"
)

func TestRedactRemovesSecrets(t *testing.T) {
	// Every line contains "leak" in the part that must disappear.
	cases := map[string]string{
		"env assignment":       `DB_PASSWORD=leakhunter2`,
		"quoted with spaces":   `password: "leak with spaces" next`,
		"json field":           `{"api_key":"leak-123","user":"bob"}`,
		"command-line flag":    `run --auth-token leak123 --verbose`,
		"url credentials":      `dial postgres://admin:leak@pw@db.internal:5432/app`,
		"bearer header":        `Authorization: Bearer leakabcdefghijklmnop`,
		"basic header":         `authorization: Basic leakdXNlcjpwYXNz`,
		"jwt":                  `got eyJhbGciOiJIUzI1NiJ9.leakeyJzdWIiOiIxMjM0.leakSflKxwRJSM`,
		"github token":         `clone with ghp_leakabcdefghijklmnopqrstuvwxyz01`,
		"alibaba access key":   `id LTAI5tleakAbCdEfGh123`,
		"email":                `notify leak.person@example.com now`,
		"unnamed random token": `using Zx9leakQ1w2E3r4T5y6U7i8O9p0AsDfGhJk`,
		"private key":          "-----BEGIN RSA PRIVATE KEY-----\nleakMIIE\n-----END RSA PRIVATE KEY-----",
		"cut-off private key":  "-----BEGIN PRIVATE KEY-----\nleakMIIE",
		"terminal color split": "PASS\x1b[31mWORD=leak\x1b[0m",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			got := Redact(text)
			if strings.Contains(got, "leak") || !strings.Contains(got, redacted) {
				t.Fatalf("Redact(%q) = %q", text, got)
			}
			if again := Redact(got); again != got {
				t.Fatalf("not idempotent: %q then %q", got, again)
			}
		})
	}
	for _, ip := range []string{"10.1.2.3", "172.16.0.9", "172.31.255.1", "192.168.1.20"} {
		if got := Redact("dial tcp " + ip + ":5432"); strings.Contains(got, ip) {
			t.Fatalf("private address kept: %q", got)
		}
	}
}

// Redaction that eats the error message would leave the model nothing to work with.
func TestRedactKeepsDiagnosticText(t *testing.T) {
	for _, text := range []string{
		"API_TOKEN must be configured",
		"sh: APP_MODE: APP_MODE is required",
		"ModuleNotFoundError: No module named 'eval_missing_entrypoint'",
		"exec /opt/app/start: no such file or directory",
		"Liveness probe failed: dial tcp 8.8.8.8:18081: connect: connection refused",
		"ValueError: invalid local configuration version",
		"KeyError: 'DATABASE_PASSWORD'",
		"pod checkout-service-worker-5d8f7c9b6d-x2x7q in namespace shop",
		"REQUIRED_ENVIRONMENT_VARIABLE_NUMBER_1 is empty",
		"/usr/local/lib/python3.12/site-packages/Django/core/management/base.py",
	} {
		if got := Redact(text); got != text {
			t.Errorf("Redact(%q) = %q", text, got)
		}
	}
}
