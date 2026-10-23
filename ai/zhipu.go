package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const zhipuEndpoint = "https://open.bigmodel.cn/api/paas/v4/chat/completions"

// Refiner asks a model to rewrite the explanation fields of a rule-based Advice.
// It never sends container logs and never changes Action; any failure returns an
// error so the caller keeps the rule-based advice.
type Refiner struct {
	APIKey string
	Model  string
	HTTP   *http.Client
	// Endpoint is overridable for tests; production uses zhipuEndpoint.
	Endpoint string
}

type refinement struct {
	Problem    string   `json:"problem"`
	Reason     string   `json:"reason"`
	Suggestion string   `json:"suggestion"`
	Cited      []string `json:"cited_events"`
}

const refineSystemPrompt = `You explain a Kubernetes Pod failure. Reply with JSON only:
{"problem": string, "reason": string, "suggestion": string, "cited_events": [string]}
cited_events must be exact substrings copied from the event lines you were given.
Do not propose commands, image names, or actions; describe causes and checks only.`

func (z *Refiner) Refine(ctx context.Context, input Input, base Advice) (Advice, error) {
	if z.APIKey == "" {
		return base, errors.New("model api key is not configured")
	}
	endpoint := z.Endpoint
	if endpoint == "" {
		endpoint = zhipuEndpoint
	}
	userPrompt := fmt.Sprintf("Observed reason: %s\nEvent lines:\n%s", input.Reason, input.Events)
	body, err := json.Marshal(map[string]any{
		"model": z.Model,
		"messages": []map[string]string{
			{"role": "system", "content": refineSystemPrompt},
			{"role": "user", "content": userPrompt},
		},
		"temperature": 0.1,
		"max_tokens":  600,
	})
	if err != nil {
		return base, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return base, err
	}
	req.Header.Set("Authorization", "Bearer "+z.APIKey)
	req.Header.Set("Content-Type", "application/json")
	client := z.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return base, errors.New("model request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return base, errors.New("model response could not be read")
	}
	if resp.StatusCode != http.StatusOK {
		// Do not include the body: it may echo request content.
		return base, fmt.Errorf("model returned status %d", resp.StatusCode)
	}
	content, err := extractContent(raw)
	if err != nil {
		return base, err
	}
	var out refinement
	if err := json.Unmarshal([]byte(stripFence(content)), &out); err != nil {
		return base, errors.New("model output is not valid JSON")
	}
	verified := verifyCitations(out.Cited, input.Events)
	if len(verified) == 0 {
		return base, errors.New("model cited no verifiable event line")
	}
	refined := base
	if out.Problem != "" {
		refined.Problem = out.Problem
	}
	if out.Reason != "" {
		refined.Reason = out.Reason
	}
	if out.Suggestion != "" {
		refined.Suggestion = out.Suggestion
	}
	refined.Evidence = append(append([]string{}, base.Evidence...),
		fmt.Sprintf("Model explanation cited %d verified event line(s); quotes are not persisted.", len(verified)))
	return refined, nil
}

func extractContent(raw []byte) (string, error) {
	var payload struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || len(payload.Choices) == 0 {
		return "", errors.New("model response has no choices")
	}
	return payload.Choices[0].Message.Content, nil
}

// stripFence tolerates a Markdown code fence around the JSON object.
func stripFence(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

// minCitationLength rejects quotes so short that they match almost any event text.
const minCitationLength = 12

// verifyCitations keeps only quotes that appear in the event text after whitespace
// normalization. Quotes are checked, not stored, so the model cannot add text the
// operator did not observe.
func verifyCitations(cited []string, events string) []string {
	haystack := normalize(events)
	var ok []string
	for _, quote := range cited {
		q := normalize(quote)
		if len([]rune(q)) >= minCitationLength && strings.Contains(haystack, q) {
			ok = append(ok, q)
		}
	}
	return ok
}

func normalize(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
