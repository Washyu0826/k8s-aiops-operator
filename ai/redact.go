package ai

import (
	"regexp"
	"strings"
)

const redacted = "[REDACTED]"

// secretWord matches names whose value is assumed to be a credential.
const secretWord = `(?:password|passwd|passphrase|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential)`

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

var redactions = []struct {
	pattern *regexp.Regexp
	replace string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|\z)`), redacted},
	// scheme://user:password@host, including passwords that contain "@".
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/]+@`), "${1}" + redacted + "@"},
	{regexp.MustCompile(`(?i)(\bbearer[ \t]+)[a-z0-9._~+/=-]{16,}`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)(\bauthorization["']?[ \t]*[:=][ \t]*["']?(?:basic|digest|token)[ \t]+)[^\s"']+`), "${1}" + redacted},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`), redacted},
	// Vendor key formats: OpenAI-style, GitHub, GitLab, Slack, AWS, Alibaba Cloud, Google.
	{regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|(?:AKIA|ASIA)[A-Z0-9]{16}|LTAI[A-Za-z0-9]{12,}|AIza[A-Za-z0-9_-]{30,})`), redacted},
	// --password value, then name=value, name: value and "name": "value".
	{regexp.MustCompile(`(?i)(--?[a-z0-9-]*` + secretWord + `[a-z0-9-]*[ \t]+)("[^"\n]*"|'[^'\n]*'|[^\s"']+)`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)([a-z0-9_.-]*` + secretWord + `[a-z0-9_.-]*["']?[ \t]*[:=][ \t]*)("[^"\n]*"|'[^'\n]*'|[^\s,;&"'}]+)`), "${1}" + redacted},
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), redacted},
	{regexp.MustCompile(`\b(?:10(?:\.\d{1,3}){3}|192\.168(?:\.\d{1,3}){2}|172\.(?:1[6-9]|2\d|3[01])(?:\.\d{1,3}){2})\b`), redacted},
}

var longToken = regexp.MustCompile(`[A-Za-z0-9+_=-]{32,}`)

// Redact removes terminal escapes and replaces credentials, email addresses
// and private IPv4 addresses. It works from patterns, so a secret printed
// without a telling name or format can still get through: it lowers the risk of
// sending logs to a model, it does not remove it. Redacting twice gives the
// same text as redacting once.
func Redact(text string) string {
	// Escapes first: one inside a secret would hide it from the patterns.
	text = ansiEscape.ReplaceAllString(text, "")
	for _, r := range redactions {
		text = r.pattern.ReplaceAllString(text, r.replace)
	}
	return longToken.ReplaceAllStringFunc(text, func(token string) string {
		if looksRandom(token) {
			return redacted
		}
		return token
	})
}

// looksRandom separates keys and digests from long but readable names, such as
// Pod names (no upper case) and environment variables (no lower case).
func looksRandom(token string) bool {
	hasDigit := strings.ContainsAny(token, "0123456789")
	hex := strings.Trim(token, "0123456789abcdef") == ""
	mixed := strings.ToLower(token) != token && strings.ToUpper(token) != token
	return hasDigit && (hex || mixed)
}
