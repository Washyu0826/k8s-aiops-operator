package ai

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Provider holds what differs between OpenAI-compatible chat APIs. Everything
// else (prompt, citation checks, limits) is shared, so models are compared on
// equal terms.
type Provider struct {
	Name         string
	Endpoint     string
	DefaultModel string
	KeyEnv       string
	// thinking returns the vendor-specific request field that turns reasoning
	// on or off. Both vendors enable it by default.
	thinking func(on bool) (field string, value any)
}

// Zhipu is the GLM platform (bigmodel.cn). GLM-5.3 and later reject requests
// that turn thinking off.
var Zhipu = Provider{
	Name:         "zhipu",
	Endpoint:     "https://open.bigmodel.cn/api/paas/v4/chat/completions",
	DefaultModel: "glm-4.5",
	KeyEnv:       "ZHIPU_API_KEY",
	thinking: func(on bool) (string, any) {
		mode := "disabled"
		if on {
			mode = "enabled"
		}
		return "thinking", map[string]string{"type": mode}
	},
}

// Qwen is Alibaba Cloud Model Studio (Bailian). API keys are bound to a region;
// the default endpoint is Beijing, other regions and workspace-specific hosts
// need LLM_ENDPOINT.
var Qwen = Provider{
	Name:         "qwen",
	Endpoint:     "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions",
	DefaultModel: "qwen3.8-flash",
	KeyEnv:       "DASHSCOPE_API_KEY",
	thinking:     func(on bool) (string, any) { return "enable_thinking", on },
}

var providers = []Provider{Zhipu, Qwen}

// DiagnoserFromEnv builds the optional model client. It returns nil without an
// error when no API key is configured, which means rules only. A contradictory
// configuration is an error rather than a fallback: silently running rules
// only would make an evaluation of the model measure the wrong thing.
//
//	LLM_PROVIDER  zhipu or qwen; optional when only one API key is set
//	LLM_MODEL     model id; defaults to the provider's DefaultModel
//	LLM_ENDPOINT  full https chat completions URL; defaults to the provider's
//	LLM_THINKING  off (default) or on
func DiagnoserFromEnv(getenv func(string) string) (*Diagnoser, error) {
	provider, err := selectProvider(getenv)
	if err != nil || provider == nil {
		return nil, err
	}
	diagnoser := &Diagnoser{
		Provider: *provider,
		APIKey:   getenv(provider.KeyEnv),
		Model:    getenv("LLM_MODEL"),
		Endpoint: getenv("LLM_ENDPOINT"),
	}
	if diagnoser.Model == "" {
		diagnoser.Model = provider.DefaultModel
	}
	if diagnoser.Endpoint != "" {
		// The API key travels in a header, so plain HTTP is refused.
		if u, err := url.Parse(diagnoser.Endpoint); err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, errors.New("LLM_ENDPOINT must be an https URL")
		}
	}
	switch thinking := getenv("LLM_THINKING"); thinking {
	case "", "off":
	case "on":
		diagnoser.Thinking = true
	default:
		return nil, fmt.Errorf("LLM_THINKING must be on or off, got %q", thinking)
	}
	return diagnoser, nil
}

func selectProvider(getenv func(string) string) (*Provider, error) {
	name := getenv("LLM_PROVIDER")
	var names, keyed []string
	var found *Provider
	for i := range providers {
		p := &providers[i]
		names = append(names, p.Name)
		hasKey := getenv(p.KeyEnv) != ""
		if name == p.Name {
			if !hasKey {
				return nil, fmt.Errorf("LLM_PROVIDER is %s but %s is not set", p.Name, p.KeyEnv)
			}
			return p, nil
		}
		if hasKey {
			keyed = append(keyed, p.KeyEnv)
			found = p
		}
	}
	if name != "" {
		return nil, fmt.Errorf("LLM_PROVIDER must be one of %s, got %q", strings.Join(names, ", "), name)
	}
	if len(keyed) > 1 {
		return nil, fmt.Errorf("%s are both set; choose one with LLM_PROVIDER", strings.Join(keyed, " and "))
	}
	return found, nil
}
