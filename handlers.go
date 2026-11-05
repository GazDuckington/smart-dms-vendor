package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

func genKey() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// app wires the store, operator config and per-tenant billing state.
type app struct {
	db       *gorm.DB
	cfg      *Config
	adminKey string
	// trustedHost is the canonical host (host:port) the gateway is served on.
	// When set, the same-origin CORS shortcut compares the request Origin
	// against this value instead of the client-supplied Host header, which
	// closes a host-header-injection bypass of per-tenant origin lists. Empty
	// means "fall back to r.Host" (dev/test default).
	trustedHost string
	corsMu      sync.RWMutex // guards corsOrigins
	corsOrigins []string     // mutable; managed via admin API
	mu          sync.Mutex   // serializes balance mutations
	webhooks    *WebhookService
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
// pass through untouched. Same-origin requests (the gateway's own admin console
// served from this same host:port) are always allowed.
//
// A browser preflight (OPTIONS) never carries the X-API-Key header, so the
// per-tenant allow-list cannot be resolved until the actual request. Preflights
// are therefore answered generically (reflecting the origin) and the actual
// request behind them is what originAllowed enforces.
func (a *app) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			if r.Method != http.MethodOptions && !a.originAllowed(r, origin) {
				writeErr(w, http.StatusForbidden, "origin not allowed")
				return
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// listAllows reports whether a CORS allow-list permits the origin: an exact
// match or a "*" wildcard (any browser origin).
func listAllows(list []string, origin string) bool {
	for _, o := range list {
		if o == "*" || o == origin {
			return true
		}
	}
	return false
}

// originAllowed reports whether a browser Origin may call the gateway. A
// request carrying a valid tenant key is checked against that tenant's own
// allow-list first; the global allow-list (GATEWAY_CORS_ORIGINS) still applies
// as a fallback for the tenant and for requests sent with the admin key.
// Same-origin requests (the embedded admin console) are always allowed.
//
// "*" in either list = any browser origin. Keys still gate access: the caller
// must present a valid X-API-Key on the actual request, and CORS responses
// never set credentials, so a third-party page cannot reuse cookies/sessions.
func (a *app) originAllowed(r *http.Request, origin string) bool {
	if t, err := a.tenantFor(r); err == nil && listAllows(t.AllowedOrigins, origin) {
		return true
	}
	a.corsMu.RLock()
	globalOK := listAllows(a.corsOrigins, origin)
	a.corsMu.RUnlock()
	if globalOK {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := a.trustedHost
	if host == "" {
		host = r.Host
	}
	return u.Host == host
}

var (
	errUnauthorized = fmt.Errorf("invalid tenant key")
	errForbidden    = fmt.Errorf("tenant disabled")
	errNoBalance    = fmt.Errorf("insufficient balance")
)

// adminOK reports whether the request carries the vendor admin key
// (GATEWAY_ADMIN_KEY) as X-API-Key — the credential the superadmin console uses.
func (a *app) adminOK(r *http.Request) bool {
	// An unconfigured admin key must never authenticate: constant-time
	// comparison of two empty strings would otherwise succeed.
	if a.adminKey == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("X-API-Key")), []byte(a.adminKey)) == 1
}

// monthUsage sums this tenant's token usage since the start of the current
// UTC month (the allotment window the subscription class dictates).
func (a *app) monthUsage(t *Tenant) (in, out, cost int64) {
	monthStart := time.Now().UTC()
	monthStart = time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
	a.db.Model(&UsageRecord{}).
		Select("COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(cost_micro),0)").
		Where("tenant_id = ? AND created_at >= ?", t.ID, monthStart).
		Row().Scan(&in, &out, &cost)
	return
}

// subscriptionFor loads the tenant's subscription class (nil-safe).
func (a *app) subscriptionFor(t *Tenant) *Subscription {
	if t.SubscriptionID == nil {
		return nil
	}
	var s Subscription
	if err := a.db.First(&s, *t.SubscriptionID).Error; err != nil {
		return nil
	}
	return &s
}

// checkAllotment returns a monthly-quota error (surfaced as 429) if charging
// `in` more input tokens would push the tenant past its subscription class's
// monthly input allotment. Output tokens are not knowable up front, so the
// input cap is the enforced gate; balance stays the hard cap on spend.
func (a *app) checkAllotment(t *Tenant, in int64) error {
	s := a.subscriptionFor(t)
	if s == nil || s.MonthlyInputTokens <= 0 {
		return nil
	}
	curIn, _, _ := a.monthUsage(t)
	if curIn+in > s.MonthlyInputTokens {
		return fmt.Errorf("monthly input token allotment exceeded (%d/%d used)", curIn, s.MonthlyInputTokens)
	}
	return nil
}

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
	raw := in*m.Price1MInMicro + out*m.Price1MOutMicro
	cost := raw / 1_000_000
	// Round up only when there is a non-zero price that truncated to zero, so
	// intentionally free models (price 0) stay free while tiny paid calls still
	// cost at least 1 micro.
	if cost == 0 && raw > 0 {
		cost = 1
	}

	a.mu.Lock()
	// Atomic conditional decrement (see note above).
	res := a.db.Model(&Tenant{}).
		Where("id = ? AND balance >= ?", t.ID, cost).
		UpdateColumn("balance", gorm.Expr("balance - ?", cost))
	charged := res.Error == nil && res.RowsAffected > 0
	chargedCost := int64(0)
	if charged {
		chargedCost = cost
	}
	a.db.Create(&UsageRecord{
		TenantID:     t.ID,
		Model:        m.ID,
		Kind:         kind,
		InputTokens:  in,
		OutputTokens: out,
		CostMicro:    chargedCost,
	})
	a.mu.Unlock()

	if charged {
		log.Printf("[meter] tenant=%d model=%s kind=%s in=%d out=%d cost_micro=%d",
			t.ID, m.ID, kind, in, out, chargedCost)
		// Soft output-allotment check: output tokens are only known after the
		// call, so we cannot block here. Log when the monthly output cap is
		// exceeded so the operator can act; the input cap remains the hard gate.
		if sub := a.subscriptionFor(t); sub != nil && sub.MonthlyOutputTokens > 0 {
			_, outToks, _ := a.monthUsage(t)
			if outToks > sub.MonthlyOutputTokens {
				log.Printf("[meter] tenant=%d exceeded monthly output allotment (%d/%d)",
					t.ID, outToks, sub.MonthlyOutputTokens)
			}
		}
		if a.webhooks != nil {
			newBalance := a.tenantBalance(t)
			a.webhooks.CheckAndAlert(t, newBalance, 0)
		}
	} else {
		log.Printf("[meter] tenant=%d insufficient balance for cost=%d (in=%d out=%d)",
			t.ID, cost, in, out)
	}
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
	tpl := a.cfg.Prompts[in.Task]
	m := a.cfg.model(in.Model)
	if m == nil || m.Kind != "chat" {
		writeErr(w, http.StatusBadRequest, "unknown chat model: "+in.Model)
		return
	}
	// Task-level model override: structured edits often need a stronger model
	// than the tenant's default chat model. An unknown override is not fatal —
	// fall back to the requested model and record why.
	if tpl.Model != "" {
		if om := a.cfg.model(tpl.Model); om != nil && om.Kind == "chat" {
			m = om
		} else {
			log.Printf("[chat] task %q pins unknown model %q; using %q", in.Task, tpl.Model, m.ID)
		}
	}
	if len(in.Messages) == 0 {
		writeErr(w, http.StatusBadRequest, "messages are required")
		return
	}
	if err := a.checkAllotment(t, estimateMsgTokens(in.Messages)); err != nil {
		writeErr(w, http.StatusTooManyRequests, err.Error())
		return
	}
	// Vendor-owned prompt template: injected as the most recent system message,
	// placed directly before the final user turn. This puts the operator's
	// instruction LAST among system messages so it dominates any client-supplied
	// system prompt (e.g. the DS AI plugin's aggressive function-calling prompt)
	// instead of being overridden by it. Falls back to prepending if the client
	// sent no user message.
	//
	// editor_chat function gate: the configured edit_phrase (e.g. "Fred, edit
	// to") in the latest user message switches to EDIT MODE — the DS's own
	// function-calling prompt is forwarded unchanged because it enforces the
	// exact [functionCalling (name)]: params format the DS executes, and the
	// phrase is stripped from the message. In CONTENT MODE that boilerplate is
	// stripped and the vendor content prompt (which contains no function
	// vocabulary) is injected, so content requests can never be hijacked into a
	// function call.
	last := lastUserMessage(in.Messages)
	phrase := a.cfg.Prompts["editor_chat"].editPhrase()
	editMode := in.Task == "editor_chat" && phrase != "" && last != "" &&
		strings.Contains(normalizeForMatch(last), normalizeForMatch(phrase))
	msgs := make([]msg, 0, len(in.Messages)+1)
	for i, m0 := range in.Messages {
		if in.Task == "editor_chat" && !editMode && m0.Role == "system" && isDSFunctionBoilerplate(m0.Content) {
			continue
		}
		content := m0.Content
		if editMode && m0.Role == "user" && i == len(in.Messages)-1 {
			content = stripPhrase(content, phrase)
		}
		msgs = append(msgs, msg{Role: m0.Role, Content: content})
	}
	prompt := ""
	if tpl.System != "" && !(in.Task == "editor_chat" && editMode) {
		prompt = tpl.System
	}
	if prompt != "" {
		lastUser := -1
		for i, m := range msgs {
			if m.Role == "user" {
				lastUser = i
			}
		}
		p := msg{Role: "system", Content: prompt}
		if lastUser >= 0 {
			msgs = append(msgs, msg{})
			copy(msgs[lastUser+1:], msgs[lastUser:])
			msgs[lastUser] = p
		} else {
			msgs = append([]msg{p}, msgs...)
		}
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
	opts := ChatOptions{
		Temperature: tpl.Temperature,
		NumCtx:      tpl.NumCtx,
		NumPredict:  tpl.NumPredict,
		Format:      tpl.Format,
	}

	if !in.Stream {
		content, tin, tout, err := prov.Chat(r.Context(), baseURL, apiKey, m.ID, msgs, false, opts, nil)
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
	_, tin, tout, err := prov.Chat(r.Context(), baseURL, apiKey, m.ID, msgs, true, opts, func(delta string) {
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

// isDSFunctionBoilerplate reports whether a client-supplied system message is
// the OnlyOffice DS AI plugin's function-calling boilerplate, which the gateway
// replaces with its own vendor prompt for editor_chat requests.
func isDSFunctionBoilerplate(content string) bool {
	return strings.Contains(content, "[functionCalling") ||
		strings.Contains(content, "AVAILABLE FUNCTIONS") ||
		strings.Contains(content, "writeMacro")
}

func lastUserMessage(msgs []chatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	return ""
}

// normalizeForMatch lowercases s, replaces punctuation with spaces and
// collapses whitespace, so "Kori, edit to ..." matches phrase "kori edit to".
func normalizeForMatch(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == ' ' {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// stripPhrase removes every case-insensitive occurrence of phrase from s,
// tolerating punctuation between its words ("Kori, edit to" -> "kori edit to").
func stripPhrase(s, phrase string) string {
	words := strings.Fields(phrase)
	if len(words) == 0 {
		return s
	}
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = regexp.QuoteMeta(w)
	}
	re := regexp.MustCompile(`(?i)` + strings.Join(parts, `\W*`))
	return strings.Join(strings.Fields(re.ReplaceAllString(s, " ")), " ")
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
	if err := a.checkAllotment(t, estimateTokens(inputs...)); err != nil {
		writeErr(w, http.StatusTooManyRequests, err.Error())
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
			"id":                        m.ID,
			"object":                    "model",
			"kind":                      m.Kind,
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
	inToks, outToks, cost := a.monthUsage(t)
	s := a.subscriptionFor(t)
	var sub *map[string]any
	if s != nil {
		sub = &map[string]any{
			"name":                  s.Name,
			"monthly_input_tokens":  s.MonthlyInputTokens,
			"monthly_output_tokens": s.MonthlyOutputTokens,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":          t.Name,
		"balance_micro": a.tenantBalance(t),
		"subscription":  sub,
		"usage_this_month": map[string]any{
			"input_tokens":  inToks,
			"output_tokens": outToks,
			"cost_micro":    cost,
		},
	})
}

// handleTopup is the vendor-side balance replenishment (guarded by the admin
// key sent as X-API-Key; the superadmin console calls this).
func (a *app) handleTopup(w http.ResponseWriter, r *http.Request) {
	if !a.adminOK(r) {
		writeErr(w, http.StatusUnauthorized, "invalid admin key")
		return
	}
	var in struct {
		Key         string `json:"key"`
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
	a.addBalance(&t, in.AmountMicro)
	writeJSON(w, http.StatusOK, map[string]any{"balance_micro": a.tenantBalance(&t)})
}

// addBalance atomically adds micro to a tenant's balance.
func (a *app) addBalance(t *Tenant, delta int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.db.Model(&Tenant{}).Where("id = ?", t.ID).
		UpdateColumn("balance", gorm.Expr("balance + ?", delta))
}

// ---------------------------------------------------------------------------
// Admin API — superadmin console (GATEWAY_ADMIN_KEY as X-API-Key). This is the
// vendor-facing surface the DMS app admin never sees: dictating subscription
// classes and each tenant's monthly token allotment, provisioning tenants and
// topping up prepaid balance.
// ---------------------------------------------------------------------------

// requireAdmin gates an admin endpoint.
func (a *app) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if a.adminOK(r) {
		return true
	}
	writeErr(w, http.StatusUnauthorized, "invalid admin key")
	return false
}

// handleListSubscriptions returns subscription classes.
// Accepts either admin key (returns all) or tenant key (returns all except Dev).
func (a *app) handleListSubscriptions(w http.ResponseWriter, r *http.Request) {
	if a.adminOK(r) {
		var subs []Subscription
		a.db.Order("name asc").Find(&subs)
		writeJSON(w, http.StatusOK, map[string]any{"data": subs})
		return
	}
	_, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid key")
		return
	}
	var subs []Subscription
	a.db.Order("name asc").Find(&subs)
	out := make([]Subscription, 0, len(subs))
	for _, s := range subs {
		if strings.EqualFold(s.Name, "dev") {
			continue
		}
		out = append(out, s)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// handleCreateSubscription adds a subscription class.
func (a *app) handleCreateSubscription(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var in struct {
		Name                string `json:"name"`
		MonthlyInputTokens  int64  `json:"monthly_input_tokens"`
		MonthlyOutputTokens int64  `json:"monthly_output_tokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	if in.MonthlyInputTokens < 0 || in.MonthlyOutputTokens < 0 {
		writeErr(w, http.StatusBadRequest, "allotments cannot be negative")
		return
	}
	s := Subscription{
		Name:                strings.TrimSpace(in.Name),
		MonthlyInputTokens:  in.MonthlyInputTokens,
		MonthlyOutputTokens: in.MonthlyOutputTokens,
	}
	if err := a.db.Create(&s).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not create subscription")
		return
	}
	writeJSON(w, http.StatusCreated, s)
}

// handleUpdateSubscription patches a class's name and/or monthly allotments.
func (a *app) handleUpdateSubscription(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in struct {
		Name                *string `json:"name"`
		MonthlyInputTokens  *int64  `json:"monthly_input_tokens"`
		MonthlyOutputTokens *int64  `json:"monthly_output_tokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	var s Subscription
	if err := a.db.First(&s, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "subscription not found")
		return
	}
	updates := map[string]any{}
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			writeErr(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		updates["name"] = strings.TrimSpace(*in.Name)
	}
	if in.MonthlyInputTokens != nil {
		if *in.MonthlyInputTokens < 0 {
			writeErr(w, http.StatusBadRequest, "allotment cannot be negative")
			return
		}
		updates["monthly_input_tokens"] = *in.MonthlyInputTokens
	}
	if in.MonthlyOutputTokens != nil {
		if *in.MonthlyOutputTokens < 0 {
			writeErr(w, http.StatusBadRequest, "allotment cannot be negative")
			return
		}
		updates["monthly_output_tokens"] = *in.MonthlyOutputTokens
	}
	if len(updates) == 0 {
		writeErr(w, http.StatusBadRequest, "no fields to update")
		return
	}
	if err := a.db.Model(&s).Updates(updates).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not update subscription")
		return
	}
	a.db.First(&s, id)
	writeJSON(w, http.StatusOK, s)
}

// handleDeleteSubscription removes a class. Referencing tenants fall back to
// unlimited (OnDelete: SET NULL).
func (a *app) handleDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := a.db.Delete(&Subscription{}, id).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not delete subscription")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// tenantAdminView is the superadmin console's tenant row. Key is only included
// in the response when it's newly generated (createTenant) to show to the
// operator once; subsequent fetches omit it to avoid leaking secrets in logs.
type tenantAdminView struct {
	ID             uint          `json:"id"`
	Name           string        `json:"name"`
	Key            string        `json:"key,omitempty"`
	BalanceMicro   int64         `json:"balance_micro"`
	Enabled        bool          `json:"enabled"`
	Subscription   *Subscription `json:"subscription,omitempty"`
	AllowedOrigins []string      `json:"allowed_origins"`
	UsageThisMonth struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
		CostMicro    int64 `json:"cost_micro"`
	} `json:"usage_this_month"`
	CreatedAt time.Time `json:"created_at"`
}

func (a *app) tenantAdminViewOf(t Tenant) tenantAdminView {
	v := tenantAdminView{
		ID:             t.ID,
		Name:           t.Name,
		BalanceMicro:   a.tenantBalance(&t),
		Enabled:        t.Enabled,
		AllowedOrigins: t.AllowedOrigins,
		CreatedAt:      t.CreatedAt,
	}
	v.Subscription = a.subscriptionFor(&t)
	in, out, cost := a.monthUsage(&t)
	v.UsageThisMonth.InputTokens = in
	v.UsageThisMonth.OutputTokens = out
	v.UsageThisMonth.CostMicro = cost
	return v
}

// handleListTenants returns every tenant with its class + current-month usage.
func (a *app) handleListTenants(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var tenants []Tenant
	a.db.Order("created_at asc").Find(&tenants)
	out := make([]tenantAdminView, 0, len(tenants))
	for _, t := range tenants {
		out = append(out, a.tenantAdminViewOf(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// handleCreateTenant provisions a tenant. The API key is generated automatically
// and returned only in this response — the operator must share it with the tenant
// via a secure channel (email, encrypted message, etc.).
func (a *app) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var in struct {
		Name           string   `json:"name"`
		BalanceMicro   int64    `json:"balance_micro"`
		SubscriptionID *uint    `json:"subscription_id"`
		AllowedOrigins []string `json:"allowed_origins"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	if in.BalanceMicro < 0 {
		writeErr(w, http.StatusBadRequest, "balance cannot be negative")
		return
	}
	if in.SubscriptionID != nil {
		var s Subscription
		if err := a.db.First(&s, *in.SubscriptionID).Error; err != nil {
			writeErr(w, http.StatusBadRequest, "unknown subscription_id")
			return
		}
	}
	gen := genKey()
	if gen == "" {
		writeErr(w, http.StatusInternalServerError, "could not generate tenant key")
		return
	}
	t := Tenant{
		Name:           strings.TrimSpace(in.Name),
		Key:            gen,
		Balance:        in.BalanceMicro,
		Enabled:        true,
		SubscriptionID: in.SubscriptionID,
		AllowedOrigins: cleanOrigins(in.AllowedOrigins),
	}
	if err := a.db.Create(&t).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not create tenant (key may already exist)")
		return
	}
	v := a.tenantAdminViewOf(t)
	v.Key = gen // include only in the create response
	writeJSON(w, http.StatusCreated, v)
}

// handleUpdateTenant patches name, enabled and/or subscription class.
func (a *app) handleUpdateTenant(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in struct {
		Name              *string   `json:"name"`
		Enabled           *bool     `json:"enabled"`
		SubscriptionID    *uint     `json:"subscription_id"` // pointer-to-pointer: nil = leave, &nil = clear
		ClearSubscription bool      `json:"clear_subscription"`
		AllowedOrigins    *[]string `json:"allowed_origins"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	var t Tenant
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	updates := map[string]any{}
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			writeErr(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		updates["name"] = strings.TrimSpace(*in.Name)
	}
	if in.Enabled != nil {
		updates["enabled"] = *in.Enabled
	}
	if in.ClearSubscription {
		updates["subscription_id"] = nil
	} else if in.SubscriptionID != nil {
		var s Subscription
		if err := a.db.First(&s, *in.SubscriptionID).Error; err != nil {
			writeErr(w, http.StatusBadRequest, "unknown subscription_id")
			return
		}
		updates["subscription_id"] = *in.SubscriptionID
	}
	if in.AllowedOrigins != nil {
		updates["allowed_origins"] = originsJSON(cleanOrigins(*in.AllowedOrigins))
	}
	if len(updates) == 0 {
		writeErr(w, http.StatusBadRequest, "no fields to update")
		return
	}
	if err := a.db.Model(&t).Updates(updates).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not update tenant")
		return
	}
	a.db.First(&t, id)
	writeJSON(w, http.StatusOK, a.tenantAdminViewOf(t))
}

// handleTenantTopup adds prepaid balance to a tenant by id.
func (a *app) handleTenantTopup(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in struct {
		AmountMicro int64 `json:"amount_micro"`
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
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	a.addBalance(&t, in.AmountMicro)
	writeJSON(w, http.StatusOK, map[string]any{"balance_micro": a.tenantBalance(&t)})
}

// handleTenantRegenerateKey rotates a tenant's API key. The new key is returned
// in the response; the old key is invalidated immediately. The operator must
// share the new key with the tenant via a secure channel.
func (a *app) handleTenantRegenerateKey(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var t Tenant
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	gen := genKey()
	if gen == "" {
		writeErr(w, http.StatusInternalServerError, "could not generate new key")
		return
	}
	if err := a.db.Model(&t).UpdateColumn("key", gen).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not update key")
		return
	}
	a.db.First(&t, id)
	v := a.tenantAdminViewOf(t)
	v.Key = gen // include only in the regenerate response
	writeJSON(w, http.StatusOK, v)
}

// handleGetTenant returns a single tenant by id.
func (a *app) handleGetTenant(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var t Tenant
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	writeJSON(w, http.StatusOK, a.tenantAdminViewOf(t))
}

// handleGetTenantKey returns a tenant's current API key. Admin-only: the key is
// stored in the clear because the gateway compares it on every tenant call, so
// the console can reveal it when the operator needs to re-share it.
func (a *app) handleGetTenantKey(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var t Tenant
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"id": t.ID, "name": t.Name, "key": t.Key})
}

// handleRegisterWebhook registers a webhook URL for a tenant.
func (a *app) handleRegisterWebhook(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid tenant id")
		return
	}
	var t Tenant
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if strings.TrimSpace(in.URL) == "" {
		writeErr(w, http.StatusBadRequest, "url is required")
		return
	}
	h, err := a.webhooks.RegisterWebhook(t.ID, strings.TrimSpace(in.URL))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not register webhook")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         h.ID,
		"url":        h.URL,
		"secret":     h.Secret,
		"enabled":    h.Enabled,
		"created_at": h.CreatedAt,
	})
}

// handleListTenantWebhooks lists all webhooks registered for a tenant.
func (a *app) handleListTenantWebhooks(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid tenant id")
		return
	}
	hooks, err := a.webhooks.ListWebhooks(uint(id))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not list webhooks")
		return
	}
	data := make([]map[string]any, 0, len(hooks))
	for _, h := range hooks {
		data = append(data, map[string]any{
			"id":         h.ID,
			"url":        h.URL,
			"enabled":    h.Enabled,
			"created_at": h.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handleDeleteWebhook removes a webhook by id.
func (a *app) handleDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid webhook id")
		return
	}
	if err := a.webhooks.DeleteWebhook(uint(id)); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not delete webhook")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTenantAlertHistory returns recent webhook dispatch history for a tenant.
func (a *app) handleTenantAlertHistory(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid tenant id")
		return
	}
	var logs []AlertLog
	a.db.Where("tenant_id = ?", id).
		Order("sent_at desc").
		Limit(100).
		Find(&logs)
	writeJSON(w, http.StatusOK, map[string]any{"data": logs})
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

// handleGetCORS returns the current allowed browser origins.
func (a *app) handleGetCORS(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	a.corsMu.RLock()
	defer a.corsMu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{"origins": a.corsOrigins})
}

// handleTenantModelUsage returns per-model usage breakdown for a tenant in the
// current month.
func (a *app) handleTenantModelUsage(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid tenant id")
		return
	}
	monthStart := time.Now().UTC()
	monthStart = time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
	type row struct {
		Model        string
		InputTokens  int64
		OutputTokens int64
		CostMicro    int64
		CallCount    int64
	}
	var rows []row
	a.db.Model(&UsageRecord{}).
		Select("model, COALESCE(SUM(input_tokens),0) as input_tokens, COALESCE(SUM(output_tokens),0) as output_tokens, COALESCE(SUM(cost_micro),0) as cost_micro, COUNT(*) as call_count").
		Where("tenant_id = ? AND created_at >= ?", id, monthStart).
		Group("model").
		Order("cost_micro DESC").
		Scan(&rows)

	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, map[string]any{
			"model":         row.Model,
			"input_tokens":  row.InputTokens,
			"output_tokens": row.OutputTokens,
			"cost_micro":    row.CostMicro,
			"call_count":    row.CallCount,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handlePutCORS replaces the allowed browser origins list. Pass {"origins": [...]}.
func (a *app) handlePutCORS(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var in struct {
		Origins []string `json:"origins"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	a.corsMu.Lock()
	a.corsOrigins = in.Origins
	a.corsMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"origins": in.Origins})
}

// tenantByPath loads a tenant by the {id} path value, writing a 400/404 error
// response and returning false if the tenant cannot be resolved.
func (a *app) tenantByPath(w http.ResponseWriter, r *http.Request) (Tenant, bool) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid tenant id")
		return Tenant{}, false
	}
	var t Tenant
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return Tenant{}, false
	}
	return t, true
}

// handleGetTenantCORS returns a tenant's per-tenant browser origin allow-list.
func (a *app) handleGetTenantCORS(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	t, ok := a.tenantByPath(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"origins":          t.AllowedOrigins,
		"effective_origin": a.effectiveOriginFor(t),
	})
}

// effectiveOriginFor returns the runtime effective allow-list for a tenant:
// the tenant's list plus the global list (the merged baseline every tenant
// inherits). Same-origin requests are always allowed and are not listed.
func (a *app) effectiveOriginFor(t Tenant) []string {
	a.corsMu.RLock()
	defer a.corsMu.RUnlock()
	return mergeUnique(t.AllowedOrigins, a.corsOrigins)
}

func mergeUnique(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, o := range list {
			if o != "" && !seen[o] {
				seen[o] = true
				out = append(out, o)
			}
		}
	}
	return out
}

// handlePutTenantCORS replaces a tenant's per-tenant browser origin allow-list.
// Pass {"origins": [...]}. An empty list restores the global default.
func (a *app) handlePutTenantCORS(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	t, ok := a.tenantByPath(w, r)
	if !ok {
		return
	}
	var in struct {
		Origins []string `json:"origins"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	in.Origins = cleanOrigins(in.Origins)
	if err := a.db.Model(&t).UpdateColumn("allowed_origins", originsJSON(in.Origins)).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not update tenant origins")
		return
	}
	a.db.First(&t, t.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"origins":          t.AllowedOrigins,
		"effective_origin": a.effectiveOriginFor(t),
	})
}

// cleanOrigins trims whitespace and drops empty entries so a stray blank line
// never silently clears a tenant's allow-list.
func cleanOrigins(list []string) []string {
	out := make([]string, 0, len(list))
	for _, o := range list {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// originsJSON encodes an origin allow-list to the JSON text the column stores.
// GORM only applies the field's json serializer on Create/Save — passing a raw
// []string through Update/UpdateColumn writes the slice's unquoted Go text, so
// handlers that patch the column in place marshal explicitly.
func originsJSON(list []string) string {
	b, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// handleConvert proxies a document conversion request to the anydoc sidecar.
// The tenant sends raw file bytes + a target format; the gateway authenticates
// the tenant, forwards to the sidecar's /convert-full endpoint, and streams
// the converted bytes back. Billing: flat fee per conversion (currently free;
// the balance check ensures the tenant is active).
func (a *app) handleConvert(w http.ResponseWriter, r *http.Request) {
	t, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	target := r.URL.Query().Get("format")
	if target == "" {
		target = r.Header.Get("X-Target-Format")
	}
	if target == "" {
		writeErr(w, http.StatusBadRequest, "missing target format (?format=docx)")
		return
	}
	// Keep conversion consistent with chat/embed: an inactive (zero-balance)
	// tenant cannot consume compute, even though conversions are currently free.
	if a.tenantBalance(t) <= 0 {
		writeErr(w, http.StatusPaymentRequired, "insufficient balance")
		return
	}
	anydocURL := os.Getenv("ANYDOC_URL")
	if anydocURL == "" {
		writeErr(w, http.StatusServiceUnavailable, "conversion service not configured")
		return
	}
	// Forward the raw bytes to the anydoc sidecar's /convert-full endpoint.
	sidecarURL := strings.TrimRight(anydocURL, "/") + "/convert-full?format=" + url.QueryEscape(target)
	proxyReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, sidecarURL, r.Body)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to build proxy request")
		return
	}
	proxyReq.Header.Set("Content-Type", "application/octet-stream")
	if fn := r.Header.Get("X-Filename"); fn != "" {
		proxyReq.Header.Set("X-Filename", fn)
	}
	proxyReq.ContentLength = r.ContentLength

	resp, err := http.DefaultClient.Do(proxyReq)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "anydoc sidecar unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()

	// Pass through the sidecar's status code and content type.
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Converted-Format", target)
	w.Header().Set("X-Tenant-Name", t.Name)
	w.WriteHeader(resp.StatusCode)
	// 32 MiB cap on conversion output.
	io.CopyN(w, resp.Body, 32<<20)
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/agent/edit", a.handleAgentEdit)
	mux.HandleFunc("POST /v1/tenant-status", a.handleTenantStatus)
	mux.HandleFunc("POST /v1/chat/completions", a.handleChat)
	mux.HandleFunc("POST /v1/embeddings", a.handleEmbed)
	mux.HandleFunc("GET /v1/models", a.handleModels)
	mux.HandleFunc("POST /v1/convert", a.handleConvert)
	mux.HandleFunc("GET /api/tenant", a.handleTenant)
	// Admin API — superadmin console backend (GATEWAY_ADMIN_KEY).
	mux.HandleFunc("POST /api/admin/topup", a.handleTopup)
	mux.HandleFunc("GET /api/admin/subscriptions", a.handleListSubscriptions)
	mux.HandleFunc("POST /api/admin/subscriptions", a.handleCreateSubscription)
	mux.HandleFunc("PUT /api/admin/subscriptions/{id}", a.handleUpdateSubscription)
	mux.HandleFunc("DELETE /api/admin/subscriptions/{id}", a.handleDeleteSubscription)
	mux.HandleFunc("GET /api/admin/tenants", a.handleListTenants)
	mux.HandleFunc("POST /api/admin/tenants", a.handleCreateTenant)
	mux.HandleFunc("GET /api/admin/tenants/{id}", a.handleGetTenant)
	mux.HandleFunc("PUT /api/admin/tenants/{id}", a.handleUpdateTenant)
	mux.HandleFunc("POST /api/admin/tenants/{id}/topup", a.handleTenantTopup)
	mux.HandleFunc("POST /api/admin/tenants/{id}/regenerate-key", a.handleTenantRegenerateKey)
	mux.HandleFunc("GET /api/admin/tenants/{id}/key", a.handleGetTenantKey)
	mux.HandleFunc("GET /api/admin/invoices", a.handleInvoices)
	mux.HandleFunc("GET /v1/invoice/{ref}", a.handleInvoiceByRef)
	mux.HandleFunc("GET /api/admin/tenants/{id}/usage-by-model", a.handleTenantModelUsage)
	mux.HandleFunc("POST /api/admin/tenants/{id}/webhooks", a.handleRegisterWebhook)
	mux.HandleFunc("GET /api/admin/tenants/{id}/webhooks", a.handleListTenantWebhooks)
	mux.HandleFunc("GET /api/admin/tenants/{id}/alerts", a.handleTenantAlertHistory)
	mux.HandleFunc("GET /api/admin/tenants/{id}/cors-origins", a.handleGetTenantCORS)
	mux.HandleFunc("PUT /api/admin/tenants/{id}/cors-origins", a.handlePutTenantCORS)
	mux.HandleFunc("DELETE /api/admin/webhooks/{id}", a.handleDeleteWebhook)
	mux.HandleFunc("GET /api/admin/cors-origins", a.handleGetCORS)
	mux.HandleFunc("PUT /api/admin/cors-origins", a.handlePutCORS)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// Serve static files from console directory. `no-cache` makes browsers
	// revalidate (Last-Modified → 304 when unchanged) instead of heuristically
	// caching an old vendor.js for hours after a gateway rebuild.
	fs := http.FileServer(http.Dir("console"))
	static := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		fs.ServeHTTP(w, r)
	})
	mux.Handle("GET /vendor.css", static)
	mux.Handle("GET /vendor.js", static)
	// Superadmin console (embedded UI, same-origin).
	mux.HandleFunc("GET /{$}", serveConsole)
	mux.HandleFunc("GET /console", serveConsole)
	mux.HandleFunc("GET /console/", serveConsole)
	return a.cors(mux)
}

// meterGuard is unused until streaming mid-call checks land; kept as a signal
// for a future pre-charge reservation.
var _ = context.Background

// Agentic document editing — runs OfficeCLI in vendor (design limit: all agent
// work stays here). All filesystem operations go through OfficeCLI so the
// gateway never manipulates Office documents directly.
func (a *app) handleAgentEdit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// The DMS backend uses the admin key; a tenant may also call this endpoint
	// directly with its own key. Without either credential, reject.
	if !a.adminOK(r) {
		if _, err := a.tenantFor(r); err != nil {
			writeErr(w, http.StatusUnauthorized, "invalid or missing api key")
			return
		}
	}

	var payload struct {
		DocPath       string           `json:"doc_path"`
		Command       string           `json:"command"` // get | view | batch | open | close | save | ...
		Commands      []map[string]any `json:"commands"`
		ContentB64    string           `json:"content_b64"` // inline document bytes (DMS path)
		Filename      string           `json:"filename"`
		Args          []string         `json:"args"` // extra officecli args, inserted before --json
		ReturnContent bool             `json:"return_content"`
	}
	// Bound the request before decoding: inline documents arrive base64-encoded,
	// so a 64 MiB file is ~86 MiB on the wire. Reject anything larger instead of
	// buffering it all in memory.
	const maxAgentBody = 96 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentBody)
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "command and doc_path or content_b64 are required"})
		return
	}
	if payload.Command == "" || (payload.DocPath == "" && payload.ContentB64 == "") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "command and doc_path or content_b64 are required"})
		return
	}

	docPath := payload.DocPath
	var cleanup func()
	if payload.ContentB64 != "" {
		raw, derr := base64.StdEncoding.DecodeString(payload.ContentB64)
		if derr != nil {
			writeErr(w, http.StatusBadRequest, "content_b64 is not valid base64")
			return
		}
		if len(raw) == 0 || len(raw) > 64<<20 {
			writeErr(w, http.StatusBadRequest, "content_b64 is empty or too large")
			return
		}
		dir, terr := os.MkdirTemp("", "officecli-edit-*")
		if terr != nil {
			writeErr(w, http.StatusInternalServerError, "could not create temp workspace")
			return
		}
		name := filepath.Base(strings.TrimSpace(payload.Filename))
		if name == "" || name == "." || name == string(filepath.Separator) {
			name = "document.docx"
		}
		docPath = filepath.Join(dir, name)
		if werr := os.WriteFile(docPath, raw, 0o600); werr != nil {
			_ = os.RemoveAll(dir)
			writeErr(w, http.StatusInternalServerError, "could not stage document")
			return
		}
		cleanup = func() { _ = os.RemoveAll(dir) }
	}
	if cleanup != nil {
		defer cleanup()
	}

	// Bound every officecli invocation. A malformed document or a wedged process
	// must not hold the gateway (and the tenant's request) open forever.
	const readTimeout, writeTimeout = 60 * time.Second, 120 * time.Second
	timeout := readTimeout
	switch payload.Command {
	case "batch", "import", "save", "close":
		timeout = writeTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	run := func(args ...string) ([]byte, error) {
		// Cleanup/save runs after the main command may have ended; give it its
		// own bounded context so a client disconnect cannot skip the flush.
		cctx, ccancel := context.WithTimeout(context.Background(), readTimeout)
		defer ccancel()
		return exec.CommandContext(cctx, "officecli", args...).Output()
	}

	args := []string{payload.Command, docPath}
	args = append(args, payload.Args...)
	args = append(args, "--json")
	cmd := exec.CommandContext(ctx, "officecli", args...)
	if payload.Command == "batch" && len(payload.Commands) > 0 {
		b, merr := json.Marshal(payload.Commands)
		if merr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid commands: " + merr.Error()})
			return
		}
		cmd.Stdin = bytes.NewReader(b)
	}
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]any{
				"error": fmt.Sprintf("officecli %s timed out after %s", payload.Command, timeout),
			})
			return
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			// The caller went away; there is nobody left to answer.
			return
		}
		code := http.StatusBadGateway
		msg := fmt.Sprintf("officecli failed: %v", err)
		if ee, ok := err.(*exec.Error); ok && strings.Contains(ee.Name, "officecli") {
			code = http.StatusServiceUnavailable
			msg = "officecli binary not available in this gateway image"
		} else if ee, ok := err.(*exec.ExitError); ok {
			msg += fmt.Sprintf(" (exit %d)", ee.ExitCode())
			if len(ee.Stderr) > 0 {
				msg += ": " + strings.TrimSpace(string(ee.Stderr))
			}
		}
		// officecli reports structured failures on STDOUT (with --json), not
		// stderr. Include it so the tenant/user sees the real cause instead of
		// a bare "exit status 1".
		if detail := strings.TrimSpace(string(out)); detail != "" {
			const maxDetail = 1200
			if len(detail) > maxDetail {
				detail = detail[:maxDetail] + "…"
			}
			msg += ": " + detail
		}
		if payload.Command == "batch" && len(payload.Commands) > 0 {
			if b, merr := json.Marshal(payload.Commands); merr == nil {
				log.Printf("[agent/edit] batch failed: %s; commands=%.3000s", msg, b)
			}
		}
		writeJSON(w, code, map[string]any{"error": msg})
		return
	}

	// Inline files are temporary: flush edits to disk and release the resident
	// handle before the temp directory is removed. Both are best-effort because
	// the requested command may itself be a read (view/get/query).
	if payload.ContentB64 != "" {
		for _, verb := range []string{"save", "close"} {
			if _, ferr := run(verb, docPath, "--json"); ferr != nil {
				log.Printf("[agent/edit] officecli %s %s: %v", verb, docPath, ferr)
			}
		}
	}

	if payload.ReturnContent {
		updated, rerr := os.ReadFile(docPath)
		if rerr != nil {
			writeErr(w, http.StatusInternalServerError, "could not read updated document")
			return
		}
		resp := map[string]any{
			"ok":          true,
			"content_b64": base64.StdEncoding.EncodeToString(updated),
		}
		if json.Valid(out) {
			resp["output"] = json.RawMessage(out)
		} else if len(out) > 0 {
			resp["output"] = string(out)
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	w.WriteHeader(200)
	_, _ = w.Write(out)
}

func (a *app) handleTenantStatus(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Status      string `json:"status"`
		Note        string `json:"note"`
		InvoiceRef  string `json:"invoice_ref"`
		Transaction string `json:"transaction_id"`
		AmountMicro int64  `json:"amount_micro"`
		ProofURL    string `json:"proof_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"bad body"}`))
		return
	}
	log.Printf("[tenant-status] %s: status=%s invoice_ref=%s tx=%s amount_micro=%d proof=%s note=%q",
		r.RemoteAddr, req.Status, req.InvoiceRef, req.Transaction, req.AmountMicro, req.ProofURL, req.Note)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	w.Write([]byte(`{"ack":"received","invoice_ref":"` + req.InvoiceRef + `"}`))
}

func (a *app) handleInvoices(w http.ResponseWriter, r *http.Request) {
	_, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// Return structured usage + subscription info for invoice cards (tenant-specific)
	w.Write([]byte(`{"invoices":[{"ref":"current","status":"usage","subscription":"see /api/tenant","usage":"see gateway usage","note":"Use gateway /api/tenant for live usage; invoice references assigned by operator at vendor console."}]}`))
}

func (a *app) handleInvoiceByRef(w http.ResponseWriter, r *http.Request) {
	_, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	ref := r.PathValue("ref")
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"invoice_ref":"` + ref + `","status":"structured","format":"json","note":"Use browser Print-to-PDF for PDF download."}`))
}
