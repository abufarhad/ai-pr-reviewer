package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type LLM interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

func NewLLM(cfg Config) LLM {
	c := &http.Client{Timeout: 5 * time.Minute}
	base := strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Provider == "openai" {
		return &openAI{key: cfg.APIKey, model: cfg.Model, base: base, http: c}
	}
	return &anthropic{key: cfg.APIKey, model: cfg.Model, base: base, http: c}
}

type anthropic struct {
	key, model, base string
	http             *http.Client
}

func (a *anthropic) Complete(ctx context.Context, system, user string) (string, error) {
	body := map[string]any{
		"model":      a.model,
		"max_tokens": 8000,
		"system":     system,
		"messages":   []map[string]string{{"role": "user", "content": user}},
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	headers := map[string]string{"x-api-key": a.key, "anthropic-version": "2023-06-01"}
	if err := postJSON(ctx, a.http, a.base+"/v1/messages", headers, body, &out); err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return sb.String(), nil
}

// openAI talks to any OpenAI-compatible chat completions API
// (OpenAI, OpenRouter, Groq, Ollama, vLLM, ...).
type openAI struct {
	key, model, base string
	http             *http.Client
}

func (o *openAI) Complete(ctx context.Context, system, user string) (string, error) {
	body := map[string]any{
		"model": o.model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	headers := map[string]string{}
	if o.key != "" {
		headers["Authorization"] = "Bearer " + o.key
	}
	if err := postJSON(ctx, o.http, o.base+"/chat/completions", headers, body, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", errors.New("empty response")
	}
	return out.Choices[0].Message.Content, nil
}

// postJSON retries on rate limits, overload and network errors.
func postJSON(ctx context.Context, c *http.Client, url string, headers map[string]string, in, out any) error {
	payload, err := json.Marshal(in)
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * 3 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("llm %d: %s", resp.StatusCode, truncate(string(data), 300))
			continue
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("llm %d: %s", resp.StatusCode, truncate(string(data), 500))
		}
		return json.Unmarshal(data, out)
	}
	return lastErr
}
