package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ChatOptions carries optional per-task sampling and structured-output settings
// configured on the request's prompt template. Zero values leave the provider
// default untouched.
type ChatOptions struct {
	Temperature *float64
	NumCtx      int
	NumPredict  int
	// NumThread pins llama.cpp CPU threads for Ollama. Ollama auto-detects only
	// the performance-core count wrong on hybrid CPUs (2 of 8 here), which
	// throttles prompt processing on large contexts. OLLAMA_NUM_THREADS is not
	// honoured per request, so the thread count must be sent as an option.
	NumThread int
	Format    string
}

// provider routes a model call to a backend the vendor controls. Every backend
// returns token counts so the gateway can meter and price the call.
type provider interface {
	Chat(ctx context.Context, baseURL, apiKey, model string, messages []msg, stream bool, opts ChatOptions, onToken func(string)) (content string, in, out int64, err error)
	Embed(ctx context.Context, baseURL, apiKey, model string, inputs []string) (vecs [][]float32, in int64, err error)
}

// msg mirrors the OpenAI message shape (content is a string; multi-modal parts
// are out of scope for now).
type msg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

var httpClient = &http.Client{Timeout: 15 * time.Minute}

// ---------------------------------------------------------------------------
// Ollama backend (local compute in dev / self-managed).
// ---------------------------------------------------------------------------

type ollamaProvider struct{}

func (ollamaProvider) Chat(ctx context.Context, baseURL, _, model string, messages []msg, stream bool, opts ChatOptions, onToken func(string)) (string, int64, int64, error) {
	body := map[string]any{"model": model, "messages": messages, "stream": stream}
	if opts.Format != "" {
		// Ollama's JSON mode constrains the reply to a single JSON value, which
		// removes the most common small-model failure (prose around the plan).
		body["format"] = opts.Format
	}
	options := map[string]any{}
	if opts.Temperature != nil {
		options["temperature"] = *opts.Temperature
	}
	if opts.NumCtx > 0 {
		options["num_ctx"] = opts.NumCtx
	}
	if opts.NumPredict > 0 {
		options["num_predict"] = opts.NumPredict
	}
	if opts.NumThread > 0 {
		options["num_thread"] = opts.NumThread
	}
	if len(options) > 0 {
		body["options"] = options
	}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/api/chat", bytes.NewReader(payload))
	if err != nil {
		return "", 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, 0, fmt.Errorf("ollama unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return "", 0, 0, fmt.Errorf("ollama status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var content strings.Builder
	var in, out int64
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var frame struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			PromptEvalCount int64 `json:"prompt_eval_count"`
			EvalCount       int64 `json:"eval_count"`
			Done            bool  `json:"done"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			continue
		}
		if frame.Message.Content != "" {
			content.WriteString(frame.Message.Content)
			if onToken != nil {
				onToken(frame.Message.Content)
			}
		}
		if frame.Done {
			in, out = frame.PromptEvalCount, frame.EvalCount
		}
	}
	if err := sc.Err(); err != nil {
		return "", 0, 0, err
	}
	return content.String(), in, out, nil
}

func (ollamaProvider) Embed(ctx context.Context, baseURL, _, model string, inputs []string) ([][]float32, int64, error) {
	body := map[string]any{"model": model, "input": inputs}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/api/embed", bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("ollama unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return nil, 0, fmt.Errorf("ollama status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Embeddings      [][]float32 `json:"embeddings"`
		PromptEvalCount int64       `json:"prompt_eval_count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, 0, err
	}
	if len(out.Embeddings) != len(inputs) {
		return nil, 0, fmt.Errorf("ollama embed returned %d vectors for %d inputs", len(out.Embeddings), len(inputs))
	}
	return out.Embeddings, out.PromptEvalCount, nil
}

// ---------------------------------------------------------------------------
// OpenAI-compatible backend (vendor-owned cloud keys: OpenAI, Anthropic-via-
// gateway, vLLM, ...). Streaming forwards SSE frames; usage is captured from
// the final frame when stream_options.include_usage is set.
// ---------------------------------------------------------------------------

type openAIProvider struct{}

func (openAIProvider) Chat(ctx context.Context, baseURL, apiKey, model string, messages []msg, stream bool, opts ChatOptions, onToken func(string)) (string, int64, int64, error) {
	body := map[string]any{"model": model, "messages": messages, "stream": stream}
	if stream {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if opts.Temperature != nil {
		body["temperature"] = *opts.Temperature
	}
	if opts.NumPredict > 0 {
		body["max_tokens"] = opts.NumPredict
	}
	if opts.Format == "json" {
		body["response_format"] = map[string]any{"type": "json_object"}
	}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return "", 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, 0, fmt.Errorf("provider unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return "", 0, 0, fmt.Errorf("provider status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var content strings.Builder
	var in, out int64
	if !stream {
		var fr struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&fr); err != nil {
			return "", 0, 0, err
		}
		if len(fr.Choices) > 0 {
			content.WriteString(fr.Choices[0].Message.Content)
			if onToken != nil {
				onToken(fr.Choices[0].Message.Content)
			}
		}
		return content.String(), fr.Usage.PromptTokens, fr.Usage.CompletionTokens, nil
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			continue
		}
		var frame struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &frame); err != nil {
			continue
		}
		if len(frame.Choices) > 0 && frame.Choices[0].Delta.Content != "" {
			content.WriteString(frame.Choices[0].Delta.Content)
			if onToken != nil {
				onToken(frame.Choices[0].Delta.Content)
			}
		}
		if frame.Usage != nil {
			in, out = frame.Usage.PromptTokens, frame.Usage.CompletionTokens
		}
	}
	return content.String(), in, out, sc.Err()
}

func (openAIProvider) Embed(ctx context.Context, baseURL, apiKey, model string, inputs []string) ([][]float32, int64, error) {
	body := map[string]any{"model": model, "input": inputs}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/embeddings", bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("provider unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return nil, 0, fmt.Errorf("provider status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var fr struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int64 `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&fr); err != nil {
		return nil, 0, err
	}
	if len(fr.Data) != len(inputs) {
		return nil, 0, fmt.Errorf("provider returned %d vectors for %d inputs", len(fr.Data), len(inputs))
	}
	vecs := make([][]float32, len(fr.Data))
	for i := range fr.Data {
		vecs[i] = fr.Data[i].Embedding
	}
	return vecs, fr.Usage.PromptTokens, nil
}

// estimateTokens is a coarse fallback (chars/4) used only when a provider
// returns zero token counts (it always does for Ollama-equivalents that omit
// them on some paths).
func estimateTokens(texts ...string) int64 {
	var n int
	for _, t := range texts {
		n += len(t) / 4
	}
	return int64(n)
}

// estimateMsgTokens approximates a chat request's input tokens before the call
// so the monthly allotment gate can run up front (chars/4 + one per message).
func estimateMsgTokens(msgs []chatMessage) int64 {
	var n int
	for _, m := range msgs {
		n += len(m.Role) + len(m.Content)
	}
	return int64(n/4 + len(msgs))
}

// estimateProviderMsgTokens is the same coarse estimate for the final messages
// after vendor prompt injection, which use the provider's msg type.
func estimateProviderMsgTokens(msgs []msg) int64 {
	var n int
	for _, m := range msgs {
		n += len(m.Role) + len(m.Content)
	}
	return int64(n/4 + len(msgs))
}
