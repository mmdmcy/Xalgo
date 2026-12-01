package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	maxTokens    = 4096
	modelTimeout = 5 * time.Minute
)

// provider is a configured model endpoint. The key is read from the
// environment when the request is made and is never stored or printed.
type provider struct {
	Kind    string `json:"provider"`
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
}

const providerHint = "set XALGO_PROVIDER (openai or anthropic), XALGO_MODEL and XALGO_API_KEY; " +
	"for another OpenAI-compatible server also XALGO_BASE_URL"

// configuredProvider reads the provider from the environment.
func configuredProvider() (*provider, error) {
	p := &provider{
		Kind:    strings.ToLower(os.Getenv("XALGO_PROVIDER")),
		BaseURL: strings.TrimRight(os.Getenv("XALGO_BASE_URL"), "/"),
		Model:   os.Getenv("XALGO_MODEL"),
	}
	switch p.Kind {
	case "":
		return nil, errorf("no_provider", providerHint, "no model provider configured")
	case "openai":
		if p.BaseURL == "" {
			p.BaseURL = "https://api.openai.com/v1"
		}
	case "anthropic":
		if p.BaseURL == "" {
			p.BaseURL = "https://api.anthropic.com"
		}
		if os.Getenv("XALGO_API_KEY") == "" {
			return nil, errorf("no_api_key", providerHint, "XALGO_API_KEY is not set")
		}
	default:
		return nil, errorf("bad_provider", providerHint, "XALGO_PROVIDER is %q; it must be openai or anthropic", p.Kind)
	}
	if p.Model == "" {
		return nil, errorf("no_model", providerHint, "XALGO_MODEL is not set")
	}
	return p, nil
}

// complete sends one system prompt and one user message and returns the
// model's text.
func (p *provider) complete(system, user string) (string, error) {
	key := os.Getenv("XALGO_API_KEY")
	var url string
	var body any
	header := http.Header{"Content-Type": {"application/json"}}
	if p.Kind == "anthropic" {
		url = p.BaseURL + "/v1/messages"
		header.Set("x-api-key", key)
		header.Set("anthropic-version", "2023-06-01")
		body = map[string]any{
			"model":      p.Model,
			"max_tokens": maxTokens,
			"system":     system,
			"messages":   []map[string]string{{"role": "user", "content": user}},
		}
	} else {
		url = p.BaseURL + "/chat/completions"
		if key != "" {
			header.Set("Authorization", "Bearer "+key)
		}
		body = map[string]any{
			"model": p.Model,
			"messages": []map[string]string{
				{"role": "system", "content": system},
				{"role": "user", "content": user},
			},
		}
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return "", errorf("bad_base_url", providerHint, "cannot build a request to %s: %v", p.BaseURL, err)
	}
	req.Header = header
	client := &http.Client{Timeout: modelTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", errorf("model_unreachable", "check XALGO_BASE_URL and the network",
			"no answer from %s within %s: %v", p.BaseURL, modelTimeout, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 500 {
			msg = msg[:500] + "..."
		}
		return "", errorf("model_error", "check XALGO_MODEL and XALGO_API_KEY",
			"%s answered %s: %s", p.BaseURL, resp.Status, msg)
	}

	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", errorf("model_error", "", "cannot read the answer from %s: %v", p.BaseURL, err)
	}
	var text string
	if p.Kind == "anthropic" {
		for _, c := range parsed.Content {
			if c.Type == "text" {
				text += c.Text
			}
		}
	} else if len(parsed.Choices) > 0 {
		text = parsed.Choices[0].Message.Content
	}
	if strings.TrimSpace(text) == "" {
		return "", errorf("empty_answer", "", "%s returned no text", p.BaseURL)
	}
	return strings.TrimSpace(text), nil
}

func (p *provider) String() string { return fmt.Sprintf("%s %s", p.Kind, p.Model) }
