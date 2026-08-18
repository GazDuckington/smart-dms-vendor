package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// app wires the store, operator config and per-tenant billing state.
type app struct {
	db          *gorm.DB
	cfg         *Config
	adminKey    string
	corsOrigins []string // allowed browser origins (comma list via GATEWAY_CORS_ORIGINS)
	mu          sync.Mutex // serializes balance mutations
}

// ---------------------------------------------------------------------------
// Auth (x-api-key header on every request)
// ---------------------------------------------------------------------------

// tenantFor authenticates a per-tenant x-api-key and returns the tenant.
func (a *app) tenantFor(r *http.Request) (*Tenant, error) {
	key := r.Header.Get("X-API-Key")
	if key == "" {
		return nil, errUnauthorized
	}
	var t Tenant
	if err := a.db.Where("key = ?", key).First(&t).Error; err != nil {
		return nil, errUnauthorized
	}
	if !t.Enabled {
		return nil, errForbidden
	}
	return &t, nil
}

// cors wraps every route: only browsers from allowed origins may call the
// gateway. Server-to-server calls (the DMS backend) have no Origin header and
// pass through untouched.
func (a *app) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !slicesContains(a.corsOrigins, origin) {
				writeErr(w, http.StatusForbidden, "origin not allowed")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func slicesContains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

var (
	errUnauthorized = fmt.Errorf("invalid tenant key")
	errForbidden    = fmt.Errorf("tenant disabled")
	errNoBalance    = fmt.Errorf("insufficient balance")
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// ---------------------------------------------------------------------------
// Metering
// ---------------------------------------------------------------------------

// meter charges the tenant for one call: computes cost from token counts and
// per-model pricing, decrements the balance and appends the ledger row.
func (a *app) meter(t *Tenant, m *ModelConfig, kind string, in, out int64) {
	cost := (in*m.Price1MInMicro + out*m.Price1MOutMicro) / 1_000_000
	if cost == 0 && (in > 0 || out > 0) {
		// Free-model calls still get a ledger row for auditing.
		cost = 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.db.Model(&Tenant{}).Where("id = ?", t.ID).
		UpdateColumn("balance", gorm.Expr("balance - ?", cost))
	a.db.Create(&UsageRecord{
		TenantID:     t.ID,
		Model:        m.ID,
		Kind:         kind,
		InputTokens:  in,
		OutputTokens: out,
		CostMicro:    cost,
	})
}

func (a *app) tenantBalance(t *Tenant) int64 {
	var cur Tenant
	if err := a.db.First(&cur, t.ID).Error; err != nil {
		return 0
	}
	return cur.Balance
}

// ---------------------------------------------------------------------------
// /v1/chat/completions
// ---------------------------------------------------------------------------

type chatRequest struct {
	Model    string          `json:"model"`
	Messages []chatMessage   `json:"messages"`
	Stream   bool            `json:"stream"`
	Task     string          `json:"task"`
	Temp     json.RawMessage `json:"temperature"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (a *app) handleChat(w http.ResponseWriter, r *http.Request) {
	t, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	var in chatRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	m := a.cfg.model(in.Model)
	if m == nil || m.Kind != "chat" {
		writeErr(w, http.StatusBadRequest, "unknown chat model: "+in.Model)
		return
	}
	if len(in.Messages) == 0 {
		writeErr(w, http.StatusBadRequest, "messages are required")
		return
	}
	// Vendor-owned prompt template: always injected as the first system
	// message for the requested task. It goes BEFORE any client-supplied
	// system message (RAG grounding, editor doc context) so the operator's
	// instruction is never overridable by the DMS.
	msgs := make([]msg, 0, len(in.Messages)+1)
	if tpl, ok := a.cfg.Prompts[in.Task]; ok && tpl.System != "" {
		msgs = append(msgs, msg{Role: "system", Content: tpl.System})
	}
	for _, m0 := range in.Messages {
		msgs = append(msgs, msg{Role: m0.Role, Content: m0.Content})
	}

	if a.tenantBalance(t) <= 0 {
		writeErr(w, http.StatusPaymentRequired, "insufficient balance")
		return
	}

	prov, ok := a.providerFor(m.Provider)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "provider not configured: "+m.Provider)
		return
	}
	baseURL := a.cfg.providerBaseURL(m.Provider)
	apiKey := a.cfg.providerAPIKey(m.Provider)

	if !in.Stream {
		content, tin, tout, err := prov.Chat(r.Context(), baseURL, apiKey, m.ID, msgs, false, nil)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		a.meter(t, m, "chat", tin, tout)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-gw",
			"object":  "chat.completion",
			"model":   m.ID,
			"created": time.Now().Unix(),
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": content},
			}},
			"usage": map[string]any{
				"prompt_tokens":     tin,
				"completion_tokens": tout,
				"total_tokens":      tin + tout,
			},
		})
		return
	}

	// Streaming: forward content deltas as OpenAI SSE, meter at the end.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	_, _ = w.Write([]byte("\n"))
	if flusher != nil {
		flusher.Flush()
	}
	writeSSE := func(frame any) {
		b, _ := json.Marshal(frame)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	_, tin, tout, err := prov.Chat(r.Context(), baseURL, apiKey, m.ID, msgs, true, func(delta string) {
		writeSSE(map[string]any{
			"id": "chatcmpl-gw", "object": "chat.completion.chunk", "model": m.ID,
			"choices": []map[string]any{{
				"index": 0, "finish_reason": nil,
				"delta": map[string]any{"role": "assistant", "content": delta},
			}},
		})
	})
	if err != nil {
		writeSSE(map[string]any{"error": map[string]any{"message": err.Error()}})
		return
	}
	writeSSE(map[string]any{
		"id": "chatcmpl-gw", "object": "chat.completion.chunk", "model": m.ID,
		"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "delta": map[string]any{}}},
	})
	writeSSE(map[string]any{
		"id": "chatcmpl-gw", "object": "chat.completion.chunk", "model": m.ID,
		"choices": []map[string]any{},
		"usage": map[string]any{
			"prompt_tokens":     tin,
			"completion_tokens": tout,
			"total_tokens":      tin + tout,
		},
	})
	a.meter(t, m, "chat", tin, tout)
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}

// ---------------------------------------------------------------------------
// /v1/embeddings
// ---------------------------------------------------------------------------

type embedRequest struct {
	Model string          `json:"model"`
	Input json.RawMessage `json:"input"`
}

func (a *app) handleEmbed(w http.ResponseWriter, r *http.Request) {
	t, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	var in embedRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	m := a.cfg.model(in.Model)
	if m == nil || m.Kind != "embed" {
		writeErr(w, http.StatusBadRequest, "unknown embedding model: "+in.Model)
		return
	}
	var inputs []string
	if err := json.Unmarshal(in.Input, &inputs); err != nil {
		var single string
		if err2 := json.Unmarshal(in.Input, &single); err2 != nil {
			writeErr(w, http.StatusBadRequest, "input must be a string or array of strings")
			return
		}
		inputs = []string{single}
	}
	if len(inputs) == 0 {
		writeErr(w, http.StatusBadRequest, "input must not be empty")
		return
	}
	if a.tenantBalance(t) <= 0 {
		writeErr(w, http.StatusPaymentRequired, "insufficient balance")
		return
	}
	prov, ok := a.providerFor(m.Provider)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "provider not configured: "+m.Provider)
		return
	}
	vecs, tin, err := prov.Embed(r.Context(), a.cfg.providerBaseURL(m.Provider), a.cfg.providerAPIKey(m.Provider), m.ID, inputs)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if tin == 0 {
		tin = estimateTokens(inputs...)
	}
	a.meter(t, m, "embed", tin, 0)
	data := make([]map[string]any, len(vecs))
	for i, v := range vecs {
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": v}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"model":  m.ID,
		"data":   data,
		"usage":  map[string]any{"prompt_tokens": tin, "total_tokens": tin},
	})
}

// ---------------------------------------------------------------------------
// /v1/models and /api/tenant
// ---------------------------------------------------------------------------

func (a *app) handleModels(w http.ResponseWriter, r *http.Request) {
	if _, err := a.tenantFor(r); err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	data := make([]map[string]any, 0, len(a.cfg.Models))
	for _, m := range a.cfg.Models {
		data = append(data, map[string]any{
			"id":      m.ID,
			"object":  "model",
			"kind":    m.Kind,
			"price_per_1m_input_micro":  m.Price1MInMicro,
			"price_per_1m_output_micro": m.Price1MOutMicro,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (a *app) handleTenant(w http.ResponseWriter, r *http.Request) {
	t, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	monthStart := time.Now().UTC()
	monthStart = time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
	var inToks, outToks, cost int64
	a.db.Model(&UsageRecord{}).
		Select("COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(cost_micro),0)").
		Where("tenant_id = ? AND created_at >= ?", t.ID, monthStart).
		Row().Scan(&inToks, &outToks, &cost)
	writeJSON(w, http.StatusOK, map[string]any{
		"name":          t.Name,
		"balance_micro": a.tenantBalance(t),
		"usage_this_month": map[string]any{
			"input_tokens":  inToks,
			"output_tokens": outToks,
			"cost_micro":    cost,
		},
	})
}

// handleTopup is the vendor-side balance replenishment (guarded by the admin
// key sent as X-API-Key; the future cloud console calls this).
func (a *app) handleTopup(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("X-API-Key"), a.adminKey) {
		writeErr(w, http.StatusUnauthorized, "invalid admin key")
		return
	}
	var in struct {
		Key        string `json:"key"`
		AmountMicro int64  `json:"amount_micro"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if in.AmountMicro <= 0 {
		writeErr(w, http.StatusBadRequest, "amount_micro must be positive")
		return
	}
	var t Tenant
	if err := a.db.Where("key = ?", in.Key).First(&t).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	a.mu.Lock()
	a.db.Model(&Tenant{}).Where("id = ?", t.ID).
		UpdateColumn("balance", gorm.Expr("balance + ?", in.AmountMicro))
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"balance_micro": a.tenantBalance(&t)})
}

func (a *app) providerFor(id string) (provider, bool) {
	switch id {
	case "ollama":
		return ollamaProvider{}, true
	case "openai":
		return openAIProvider{}, true
	}
	return nil, false
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", a.handleChat)
	mux.HandleFunc("POST /v1/embeddings", a.handleEmbed)
	mux.HandleFunc("GET /v1/models", a.handleModels)
	mux.HandleFunc("GET /api/tenant", a.handleTenant)
	mux.HandleFunc("POST /api/admin/topup", a.handleTopup)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return a.cors(mux)
}

// meterGuard is unused until streaming mid-call checks land; kept as a signal
// for a future pre-charge reservation.
var _ = context.Background