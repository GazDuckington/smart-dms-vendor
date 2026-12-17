package main

import (
	"errors"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// ProviderConfig points at a model backend the gateway routes to. The gateway
// OWNS these: self-hosted clients never see them.
type ProviderConfig struct {
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"` // env var holding the provider key
	// NumThreads pins CPU threads for local Ollama compute (llama.cpp
	// num_thread). 0 lets Ollama auto-detect. Auto-detect undercounts hybrid
	// CPUs, so long RAG prompts can take 2x longer than necessary.
	NumThreads int `yaml:"num_threads"`
}

// ModelConfig is one billable model. Kind is "chat" or "embed". Prices are
// per 1M tokens in micro-USD (so $2/1M input = 2000000).
type ModelConfig struct {
	ID              string `yaml:"id"`
	Kind            string `yaml:"kind"`
	Provider        string `yaml:"provider"`
	Price1MInMicro  int64  `yaml:"price_per_1m_input_micro"`
	Price1MOutMicro int64  `yaml:"price_per_1m_output_micro"`
}

// PromptTemplate is vendor-owned instruction text injected for a task. The
// DMS references tasks by id; the exact wording is never client-controlled.
type PromptTemplate struct {
	System string   `yaml:"system"`
	Skills []string `yaml:"skills"`
	// Model, when non-empty, pins the task to a specific chat model regardless
	// of the model the client requested. Structured tasks (office_edit) use it
	// to get a stronger model without every tenant having to know which one.
	Model string `yaml:"model"`
	// Temperature overrides the provider default. Pointer so an explicit 0
	// (fully deterministic planning) is distinguishable from "unset".
	Temperature *float64 `yaml:"temperature"`
	// NumCtx caps the model's context window (Ollama). 0 = provider default.
	NumCtx int `yaml:"num_ctx"`
	// NumPredict caps generated tokens. 0 = provider default.
	NumPredict int `yaml:"num_predict"`
	// Format requests structured output: "json" enables Ollama JSON mode (and
	// OpenAI response_format=json_object). Empty = ordinary text.
	Format string `yaml:"format"`
	// MascotName, when non-empty, is the editor chatbot's name. It builds the
	// edit phrase "<mascot> edit to": when the user's latest message contains
	// that phrase (case-insensitive, punctuation-tolerant), the DS AI plugin's
	// function-calling prompt is forwarded unchanged — it enforces the exact
	// [functionCalling (functionName)]: params format the editor executes — and
	// the phrase is stripped from the message. Otherwise the content prompt
	// (which contains no function vocabulary) is used, so content requests can
	// never be hijacked by a function call. Empty = never allow function calls
	// from the editor chat.
	MascotName string `yaml:"mascot_name"`
}

// editPhrase is the "<mascot> edit to" invocation phrase, or "" when no mascot
// is configured (functions disabled for editor_chat).
func (t PromptTemplate) editPhrase() string {
	if name := strings.TrimSpace(t.MascotName); name != "" {
		return name + " edit to"
	}
	return ""
}

// defaultOutputReserveTokens protects deployments that upgrade the binary but
// keep an older config.yaml without a billing section. Without a nonzero
// default the output reserve would silently fail open.
const defaultOutputReserveTokens = 4096

// defaultIDRPerUSD is the fallback manual-invoice conversion rate: 1 USD =
// Rp16,000. It is a stable operator-controlled rate, not a live FX quote; set
// billing.idr_per_usd in config.yaml or GATEWAY_IDR_PER_USD in the environment
// to change it. The rate used is frozen on each invoice at creation time.
const defaultIDRPerUSD int64 = 16000

// BillingConfig controls the pre-flight spend guard. DefaultOutputReserveTokens
// is applied to every chat call that does not pin num_predict in its task, so
// a client cannot avoid the output reserve by omitting or changing "task".
// IDRPerUSD converts a manual IDR invoice into the gateway's micro-USD ledger.
type BillingConfig struct {
	DefaultOutputReserveTokens int   `yaml:"default_output_reserve_tokens"`
	IDRPerUSD                  int64 `yaml:"idr_per_usd"`
}

// Config is the operator-owned gateway configuration (mounted read-only).
type Config struct {
	Providers map[string]ProviderConfig `yaml:"providers"`
	Models    []ModelConfig             `yaml:"models"`
	Prompts   map[string]PromptTemplate `yaml:"prompts"`
	Billing   BillingConfig             `yaml:"billing"`
}

// outputReserveTokens returns the output tokens reserved for a task. A task
// override always wins; otherwise the operator's global default applies.
func (c *Config) outputReserveTokens(tpl PromptTemplate) int64 {
	if tpl.NumPredict > 0 {
		return int64(tpl.NumPredict)
	}
	if c != nil && c.Billing.DefaultOutputReserveTokens > 0 {
		return int64(c.Billing.DefaultOutputReserveTokens)
	}
	return 0
}

func loadGatewayConfig(path string) (*Config, error) {
	if path == "" {
		return nil, errors.New("GATEWAY_CONFIG_PATH is required")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.Models) == 0 {
		return nil, errors.New("config: no models defined")
	}
	applyConfigDefaults(&cfg)
	if err := validatePromptSkills(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// applyConfigDefaults fills safety-critical values that must never silently be
// zero. Operators can still raise the reserve; a missing or invalid value
// falls back to the safe default instead of disabling the output cap.
func applyConfigDefaults(cfg *Config) {
	if cfg.Billing.DefaultOutputReserveTokens <= 0 {
		cfg.Billing.DefaultOutputReserveTokens = defaultOutputReserveTokens
	}
	if cfg.Billing.IDRPerUSD <= 0 {
		cfg.Billing.IDRPerUSD = defaultIDRPerUSD
	}
}

// providerAPIKey resolves a provider's credential from its env var name.
func (c *Config) providerAPIKey(provider string) string {
	p, ok := c.Providers[provider]
	if !ok {
		return ""
	}
	return os.Getenv(p.APIKeyEnv)
}

func (c *Config) providerBaseURL(provider string) string {
	p, ok := c.Providers[provider]
	if !ok {
		return ""
	}
	// Env override wins: e.g. OLLAMA_BASE_URL=http://host.docker.internal:11434
	// lets a dockerized gateway reach the host's Ollama without shared networks.
	if v := os.Getenv(strings.ToUpper(provider) + "_BASE_URL"); v != "" {
		return v
	}
	return p.BaseURL
}

// providerNumThreads returns the configured llama.cpp thread count for a
// provider, or 0 to leave the provider default. Only local Ollama honours
// num_thread; cloud providers ignore it.
func (c *Config) providerNumThreads(provider string) int {
	p, ok := c.Providers[provider]
	if !ok {
		return 0
	}
	return p.NumThreads
}

func (c *Config) model(id string) *ModelConfig {
	for i := range c.Models {
		if c.Models[i].ID == id {
			return &c.Models[i]
		}
	}
	return nil
}

func (c *Config) chatModels() []ModelConfig {
	var out []ModelConfig
	for _, m := range c.Models {
		if m.Kind == "chat" {
			out = append(out, m)
		}
	}
	return out
}

func (c *Config) embedModel() *ModelConfig {
	for i := range c.Models {
		if c.Models[i].Kind == "embed" {
			return &c.Models[i]
		}
	}
	return nil
}
