package main

import (
	"time"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func testApp(t *testing.T, models []ModelConfig) (*app, *Tenant) {
	t.Helper()
	dsn := "file:" + t.Name() + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&Subscription{}, &Tenant{}, &UsageRecord{}, &BillingEvent{}, &Invoice{}); err != nil {
		t.Fatal(err)
	}
	sub := Subscription{Name: "Test Plan", MonthlyInputTokens: 1000, MonthlyOutputTokens: 500, BillingMode: billingModePrepaid}
	if err := db.Create(&sub).Error; err != nil {
		t.Fatal(err)
	}
	tenant := Tenant{Name: "Test", Key: "tenant-key-1", Balance: 10_000_000, Enabled: true, SubscriptionID: &sub.ID}
	if err := db.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Providers: map[string]ProviderConfig{}, Models: models, Prompts: map[string]PromptTemplate{
		"rag_chat": {System: "You are Smart DMS."},
	}}
	return &app{db: db, cfg: cfg, adminKey: "admin-key", idrPerUSD: defaultIDRPerUSD}, &tenant
}

func doJSON(t *testing.T, h http.Handler, method, path, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// fakeOpenAI is an OpenAI-compatible chat + embeddings endpoint with usage.
func fakeOpenAI(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/chat/completions":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			msgs, _ := in["messages"].([]any)
			content := "fake reply"
			if len(msgs) > 0 {
				if m, ok := msgs[0].(map[string]any); ok {
					content = m["role"].(string) + ":" + m["content"].(string)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/embeddings":
			var in struct {
				Input any `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			n := 1
			if arr, ok := in.Input.([]any); ok {
				n = len(arr)
			}
			data := make([]map[string]any, n)
			for i := 0; i < n; i++ {
				data[i] = map[string]any{"object": "embedding", "index": i, "embedding": []float32{0.1, 0.2}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":  data,
				"usage": map[string]any{"prompt_tokens": 10 * n, "total_tokens": 10 * n},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestChatMetersAndPrices(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{
		{ID: "gpt-mini", Kind: "chat", Provider: "openai", Price1MInMicro: 150000, Price1MOutMicro: 600000},
	})
	a.cfg.Prompts["rag_chat"] = PromptTemplate{
		System: "You are Smart DMS.",
		Skills: []string{"markdown-mermaid"},
	}
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "gpt-mini", "task": "rag_chat",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	// 10 input * 0.15 + 5 output * 0.60 = 1.5 + 3.0 = 4.5 micro
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	choices := resp["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	// The gateway must have injected the vendor prompt template.
	if got := msg["content"].(string); !strings.Contains(got, "You are Smart DMS.") || !strings.Contains(got, "pie showData") {
		t.Fatalf("content = %q, want base prompt and configured skill injected", got)
	}
	var cur Tenant
	a.db.First(&cur, tenant.ID)
	want := int64(160_000_000_000 - 64_000)
	if cur.BalanceTokenMicro != want {
		t.Fatalf("balance = %d, want %d", cur.BalanceTokenMicro, want)
	}
	var recs []UsageRecord
	a.db.Find(&recs)
	if len(recs) != 1 || recs[0].InputTokens != 10 || recs[0].OutputTokens != 5 ||
		recs[0].CostMicro != 4 || recs[0].AttemptedCostMicro != 4 || recs[0].ChargeStatus != "paid" {
		t.Fatalf("ledger = %+v", recs)
	}
}

func TestPreflightRejectsUnaffordableInput(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "reply"}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11},
		})
	}))
	t.Cleanup(srv.Close)

	a, tenant := testApp(t, []ModelConfig{
		{ID: "gpt-mini", Kind: "chat", Provider: "openai", Price1MInMicro: 1_000_000},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	// One micro left, but the prompt alone reserves ~26 micro.
	a.db.Model(&Tenant{}).Where("id = ?", tenant.ID).UpdateColumn("balance", 1)

	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "gpt-mini", "task": "rag_chat",
		"messages": []map[string]string{{"role": "user", "content": strings.Repeat("x", 100)}},
	})
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (body=%s)", w.Code, w.Body.String())
	}
	if calls != 0 {
		t.Fatalf("provider called %d times, want 0", calls)
	}
	var recs []UsageRecord
	a.db.Find(&recs)
	if len(recs) != 0 {
		t.Fatalf("ledger = %+v, want no row for a rejected call", recs)
	}
}

func TestUnknownTaskUsesGlobalOutputReserve(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "reply"}}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	t.Cleanup(srv.Close)

	a, tenant := testApp(t, []ModelConfig{
		{ID: "gpt-mini", Kind: "chat", Provider: "openai", Price1MOutMicro: 1_000_000},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	// No task in the body: the operator's global reserve must still apply.
	a.cfg.Billing.DefaultOutputReserveTokens = 4
	a.db.Model(&Tenant{}).Where("id = ?", tenant.ID).UpdateColumn("balance", 3)

	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model":    "gpt-mini",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (body=%s)", w.Code, w.Body.String())
	}
	if calls != 0 {
		t.Fatalf("provider called %d times, want 0", calls)
	}
}

func TestReserveSpendAccountsForInflightCalls(t *testing.T) {
	a, tenant := testApp(t, []ModelConfig{
		{ID: "gpt-mini", Kind: "chat", Provider: "openai", Price1MInMicro: 1_000_000},
	})
	m := &a.cfg.Models[0]
	a.db.Model(&Tenant{}).Where("id = ?", tenant.ID).UpdateColumn("balance", 10)

	id, err := a.reserveSpend(tenant, m, 6, 0)
	if err != nil {
		t.Fatalf("first reservation: %v", err)
	}
	if _, err := a.reserveSpend(tenant, m, 6, 0); err == nil {
		t.Fatal("second concurrent reservation should fail against held balance")
	}
	a.releaseSpend(id)
	if _, err := a.reserveSpend(tenant, m, 6, 0); err != nil {
		t.Fatalf("reservation after release: %v", err)
	}
}

func TestMeterRecordsInsufficientCharge(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{
		// No input price so pre-flight passes; 1 micro/output token makes the
		// real 5-token reply more expensive than the remaining balance.
		{ID: "gpt-mini", Kind: "chat", Provider: "openai", Price1MOutMicro: 1_000_000},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	// Reserve only 1 output token so the real 5-token reply still exceeds the
	// remaining balance and exercises the insufficient-charge ledger path.
	a.cfg.Billing.DefaultOutputReserveTokens = 1
	a.db.Model(&Tenant{}).Where("id = ?", tenant.ID).UpdateColumn("balance", 1)

	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "gpt-mini", "task": "rag_chat",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var cur Tenant
	a.db.First(&cur, tenant.ID)
	if cur.Balance != 1 {
		t.Fatalf("balance = %d, want 1", cur.Balance)
	}
	var recs []UsageRecord
	a.db.Find(&recs)
	if len(recs) != 1 {
		t.Fatalf("ledger rows = %d, want 1", len(recs))
	}
	if recs[0].AttemptedCostMicro != 5 || recs[0].CostMicro != 0 || recs[0].ChargeStatus != "insufficient" {
		t.Fatalf("ledger = %+v, want attempted=5 cost=0 status=insufficient", recs[0])
	}
}

func TestTokenPurchaseIsIdempotent(t *testing.T) {
	a, tenant := testApp(t, nil)
	path := "/api/admin/tenants/" + strconv.Itoa(int(tenant.ID)) + "/token-purchases"
	body := map[string]any{"amount_micro": 1000, "idempotency_key": "PAY-1"}

	first := doJSON(t, a.routes(), "POST", path, a.adminKey, body)
	if first.Code != http.StatusOK {
		t.Fatalf("first token purchase = %d, body=%s", first.Code, first.Body.String())
	}
	second := doJSON(t, a.routes(), "POST", path, a.adminKey, body)
	if second.Code != http.StatusOK {
		t.Fatalf("second token purchase = %d, body=%s", second.Code, second.Body.String())
	}
	var res struct {
		BalanceMicro int64 `json:"balance_micro"`
		Duplicate    bool  `json:"duplicate"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Duplicate || res.BalanceMicro != 160_016_000_000 {
		t.Fatalf("retry result = %+v, want duplicate with balance 160016000000", res)
	}
	var events []BillingEvent
	a.db.Find(&events)
	if len(events) != 1 || events[0].Kind != billingKindTokenPurchase || events[0].Status != billingStatusCredited {
		t.Fatalf("billing events = %+v", events)
	}
}

func TestTenantProofPendingThenApprovedOnce(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()
	proof := map[string]any{
		"status": "paid", "invoice_ref": "INV-9", "transaction_id": "TX-9",
		"amount_micro": 5000, "proof_url": "https://pay.test/INV-9",
	}

	first := doJSON(t, r, "POST", "/v1/tenant-status", tenant.Key, proof)
	if first.Code != http.StatusOK {
		t.Fatalf("first proof = %d, body=%s", first.Code, first.Body.String())
	}
	var firstRes struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(first.Body.Bytes(), &firstRes)
	if firstRes.Status != billingStatusPending {
		t.Fatalf("proof status = %q, want pending", firstRes.Status)
	}

	second := doJSON(t, r, "POST", "/v1/tenant-status", tenant.Key, proof)
	var secondRes struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(second.Body.Bytes(), &secondRes)
	if second.Code != http.StatusOK || secondRes.Status != "duplicate" {
		t.Fatalf("retry = %d %q, want 200 duplicate", second.Code, secondRes.Status)
	}
	if got := a.tenantBalanceByID(tenant.ID); got != 160_000_000_000 {
		t.Fatalf("balance before approval = %d, want 160000000000", got)
	}

	var ev BillingEvent
	if err := a.db.Where("external_ref = ?", "pending:"+strconv.Itoa(int(tenant.ID))+":TX-9").First(&ev).Error; err != nil {
		t.Fatal(err)
	}
	approvePath := "/api/admin/billing-events/" + strconv.Itoa(int(ev.ID)) + "/approve"
	approved := doJSON(t, r, "POST", approvePath, a.adminKey, nil)
	if approved.Code != http.StatusOK {
		t.Fatalf("approve = %d, body=%s", approved.Code, approved.Body.String())
	}
	var apRes struct {
		Changed      bool  `json:"changed"`
		BalanceMicro int64 `json:"balance_micro"`
	}
	_ = json.Unmarshal(approved.Body.Bytes(), &apRes)
	if !apRes.Changed || apRes.BalanceMicro != 160_080_000_000 {
		t.Fatalf("approve result = %+v, want changed +5000", apRes)
	}

	again := doJSON(t, r, "POST", approvePath, a.adminKey, nil)
	var againRes struct {
		Changed      bool  `json:"changed"`
		BalanceMicro int64 `json:"balance_micro"`
	}
	_ = json.Unmarshal(again.Body.Bytes(), &againRes)
	if again.Code != http.StatusOK || againRes.Changed || againRes.BalanceMicro != 160_080_000_000 {
		t.Fatalf("second approve = %d %+v, want no-op", again.Code, againRes)
	}
}

func TestAdminProofCreditsDirectly(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()
	proof := map[string]any{
		"tenant_key": tenant.Key, "invoice_ref": "INV-ADMIN",
		"transaction_id": "TX-ADMIN", "amount_micro": 2000,
	}

	// A tenant key must never be accepted on the crediting endpoint, even if
	// the body contains a tenant_key field.
	if w := doJSON(t, r, "POST", "/api/admin/payment-proof", tenant.Key, proof); w.Code != http.StatusUnauthorized {
		t.Fatalf("tenant key on admin proof = %d, want 401", w.Code)
	}

	w := doJSON(t, r, "POST", "/api/admin/payment-proof", a.adminKey, proof)
	if w.Code != http.StatusOK {
		t.Fatalf("admin proof = %d, body=%s", w.Code, w.Body.String())
	}
	var res struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Status != billingStatusCredited {
		t.Fatalf("status = %q, want credited", res.Status)
	}
	if got := a.tenantBalanceByID(tenant.ID); got != 160_032_000_000 {
		t.Fatalf("balance = %d, want 160032000000", got)
	}
}

func TestTenantProofCannotPoisonAdminCreditKey(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()
	shared := map[string]any{
		"invoice_ref": "INV-SHARED", "transaction_id": "TX-SHARED",
	}
	tenantProof := map[string]any{
		"invoice_ref": "INV-SHARED", "transaction_id": "TX-SHARED", "amount_micro": 1000,
	}
	adminCredit := map[string]any{
		"tenant_key": tenant.Key, "invoice_ref": "INV-SHARED",
		"transaction_id": "TX-SHARED", "amount_micro": 2000,
	}

	if w := doJSON(t, r, "POST", "/v1/tenant-status", tenant.Key, tenantProof); w.Code != http.StatusOK {
		t.Fatalf("tenant proof = %d, body=%s", w.Code, w.Body.String())
	}
	w := doJSON(t, r, "POST", "/api/admin/payment-proof", a.adminKey, adminCredit)
	if w.Code != http.StatusOK {
		t.Fatalf("admin credit = %d, body=%s", w.Code, w.Body.String())
	}
	var res struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Status != billingStatusCredited {
		t.Fatalf("status = %q, want credited (shared ref %v)", res.Status, shared)
	}
	if got := a.tenantBalanceByID(tenant.ID); got != 160_032_000_000 {
		t.Fatalf("balance = %d, want 160032000000", got)
	}
	var events []BillingEvent
	a.db.Order("id").Find(&events)
	if len(events) != 2 {
		t.Fatalf("billing events = %+v, want pending + credited", events)
	}
	if events[0].Status != billingStatusPending || events[1].Status != billingStatusCredited {
		t.Fatalf("billing events = %+v, want pending then credited", events)
	}

	// Approving the stale pending row must not credit the same payment twice.
	approve := doJSON(t, r, "POST",
		"/api/admin/billing-events/"+strconv.Itoa(int(events[0].ID))+"/approve", a.adminKey, nil)
	if approve.Code != http.StatusConflict {
		t.Fatalf("stale approval = %d, want 409 (body=%s)", approve.Code, approve.Body.String())
	}
	if got := a.tenantBalanceByID(tenant.ID); got != 160_032_000_000 {
		t.Fatalf("balance after stale approval = %d, want 160032000000", got)
	}
}

func TestCreateInvoiceAutoGeneratesRef(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()
	body := map[string]any{"tenant_id": tenant.ID, "currency": "IDR", "amount_micro": 1_000_000}

	refs := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, body)
		if w.Code != http.StatusCreated {
			t.Fatalf("create %d = %d, body=%s", i, w.Code, w.Body.String())
		}
		var inv Invoice
		if err := json.Unmarshal(w.Body.Bytes(), &inv); err != nil {
			t.Fatal(err)
		}
		if !invoiceRefRE.MatchString(inv.Ref) {
			t.Fatalf("ref %q does not match invoiceRefRE", inv.Ref)
		}
		if inv.Status != invoiceStatusDraft || inv.TenantID != tenant.ID || inv.TokenCreditsMicro != 1_000_000 {
			t.Fatalf("invoice = %+v", inv)
		}
		refs = append(refs, inv.Ref)
	}
	if refs[0] == refs[1] {
		t.Fatalf("two blank-ref invoices got the same ref %q", refs[0])
	}
	var count int64
	if err := a.db.Model(&Invoice{}).Where("tenant_id = ?", tenant.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("invoice count = %d, want 2", count)
	}

	// Explicit invalid refs are still rejected with the original guidance.
	bad := map[string]any{"ref": "!!", "tenant_id": tenant.ID, "currency": "IDR", "amount_micro": 1000}
	if w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, bad); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid explicit ref = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
}

func TestManualInvoiceLifecycle(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()
	create := map[string]any{
		"ref": "INV-2026-001", "tenant_id": tenant.ID, "currency": "USD", "amount_micro": 5000,
		"period_start": "2026-11-01", "period_end": "2026-11-30", "due_date": "2026-12-05",
	}

	if w := doJSON(t, r, "POST", "/api/admin/invoices", tenant.Key, create); w.Code != http.StatusUnauthorized {
		t.Fatalf("tenant key create = %d, want 401 (body=%s)", w.Code, w.Body.String())
	}
	w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, create)
	if w.Code != http.StatusCreated {
		t.Fatalf("create invoice = %d, body=%s", w.Code, w.Body.String())
	}
	var inv Invoice
	if err := json.Unmarshal(w.Body.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}
	if inv.Status != invoiceStatusDraft || inv.AmountMicro != 5000 || inv.TenantName != tenant.Name {
		t.Fatalf("invoice = %+v, want draft/5000/%s", inv, tenant.Name)
	}

	// A tenant key still works on the list endpoint: the DMS proxy uses it.
	list := doJSON(t, r, "GET", "/api/admin/invoices", tenant.Key, nil)
	var listRes struct {
		Data []Invoice `json:"data"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	if list.Code != http.StatusOK || len(listRes.Data) != 1 || listRes.Data[0].Ref != inv.Ref {
		t.Fatalf("tenant list = %d %+v", list.Code, listRes)
	}

	other := Tenant{Name: "Other", Key: "tenant-key-2", Balance: 100, Enabled: true}
	if err := a.db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if w := doJSON(t, r, "GET", "/v1/invoice/"+inv.Ref, other.Key, nil); w.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant invoice detail = %d, want 404", w.Code)
	}

	voidRef := "INV-VOIDED"
	if w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, map[string]any{
		"ref": voidRef, "tenant_id": tenant.ID, "currency": "USD", "amount_micro": 9000,
	}); w.Code != http.StatusCreated {
		t.Fatalf("create void invoice = %d, body=%s", w.Code, w.Body.String())
	}
	if w := doJSON(t, r, "POST", "/api/admin/invoices/"+voidRef+"/void", a.adminKey, nil); w.Code != http.StatusOK {
		t.Fatalf("void draft = %d, body=%s", w.Code, w.Body.String())
	}
	if w := doJSON(t, r, "POST", "/api/admin/invoices/"+voidRef+"/mark-paid", a.adminKey, nil); w.Code != http.StatusConflict {
		t.Fatalf("mark void invoice paid = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if got := a.tenantBalanceByID(tenant.ID); got != 160_000_000_000 {
		t.Fatalf("balance after void mark-paid = %d, want unchanged", got)
	}

	sent := doJSON(t, r, "POST", "/api/admin/invoices/"+inv.Ref+"/send", a.adminKey, nil)
	var sentRes struct {
		Invoice Invoice `json:"invoice"`
		Changed bool    `json:"changed"`
	}
	if err := json.Unmarshal(sent.Body.Bytes(), &sentRes); err != nil {
		t.Fatal(err)
	}
	if sent.Code != http.StatusOK || !sentRes.Changed || sentRes.Invoice.Status != invoiceStatusSent {
		t.Fatalf("send = %d %+v", sent.Code, sentRes)
	}

	paid := doJSON(t, r, "POST", "/api/admin/invoices/"+inv.Ref+"/mark-paid", a.adminKey,
		map[string]any{"transaction_id": "TX-INV-1"})
	var paidRes struct {
		Invoice      Invoice `json:"invoice"`
		Changed      bool    `json:"changed"`
		BalanceMicro int64   `json:"balance_micro"`
	}
	if err := json.Unmarshal(paid.Body.Bytes(), &paidRes); err != nil {
		t.Fatal(err)
	}
	if paid.Code != http.StatusOK || !paidRes.Changed || paidRes.BalanceMicro != 160_080_000_000 {
		t.Fatalf("mark-paid = %d %+v", paid.Code, paidRes)
	}
	if paidRes.Invoice.Status != invoiceStatusPaid || paidRes.Invoice.BillingEventID == nil {
		t.Fatalf("paid invoice = %+v, want linked billing event", paidRes.Invoice)
	}

	again := doJSON(t, r, "POST", "/api/admin/invoices/"+inv.Ref+"/mark-paid", a.adminKey, nil)
	var againRes struct {
		Changed      bool  `json:"changed"`
		BalanceMicro int64 `json:"balance_micro"`
	}
	_ = json.Unmarshal(again.Body.Bytes(), &againRes)
	if again.Code != http.StatusOK || againRes.Changed || againRes.BalanceMicro != 160_080_000_000 {
		t.Fatalf("mark-paid retry = %d %+v, want no-op", again.Code, againRes)
	}
	var events []BillingEvent
	a.db.Find(&events)
	if len(events) != 1 || events[0].Kind != billingKindInvoice || events[0].Status != billingStatusCredited {
		t.Fatalf("billing events = %+v, want one credited invoice event", events)
	}
	if w := doJSON(t, r, "POST", "/api/admin/invoices/"+inv.Ref+"/void", a.adminKey, nil); w.Code != http.StatusConflict {
		t.Fatalf("void paid invoice = %d, want 409", w.Code)
	}
}

func TestManualInvoiceCannotDoubleCreditApprovedProof(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()
	ref := "INV-SHARED-MANUAL"
	w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, map[string]any{
		"ref": ref, "tenant_id": tenant.ID, "currency": "USD", "amount_micro": 7000,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create invoice = %d, body=%s", w.Code, w.Body.String())
	}
	proof := map[string]any{"status": "paid", "invoice_ref": ref, "amount_micro": 7000}
	if w := doJSON(t, r, "POST", "/v1/tenant-status", tenant.Key, proof); w.Code != http.StatusOK {
		t.Fatalf("tenant proof = %d, body=%s", w.Code, w.Body.String())
	}
	var ev BillingEvent
	external := "pending:" + strconv.Itoa(int(tenant.ID)) + ":" + ref
	if err := a.db.Where("external_ref = ?", external).First(&ev).Error; err != nil {
		t.Fatal(err)
	}
	if w := doJSON(t, r, "POST", "/api/admin/billing-events/"+strconv.Itoa(int(ev.ID))+"/approve", a.adminKey, nil); w.Code != http.StatusOK {
		t.Fatalf("approve proof = %d, body=%s", w.Code, w.Body.String())
	}
	paid := doJSON(t, r, "POST", "/api/admin/invoices/"+ref+"/mark-paid", a.adminKey, nil)
	if paid.Code != http.StatusConflict {
		t.Fatalf("mark paid after approved proof = %d, want 409 (body=%s)", paid.Code, paid.Body.String())
	}
	if got := a.tenantBalanceByID(tenant.ID); got != 160_112_000_000 {
		t.Fatalf("balance = %d, want 160112000000", got)
	}
}

func TestManualInvoiceLinesValidation(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()
	lines := []map[string]any{{"description": "AI usage", "quantity": 2, "unit_amount_micro": 2500}}
	mismatch := map[string]any{"ref": "INV-LINES-BAD", "tenant_id": tenant.ID, "currency": "USD", "amount_micro": 6000, "lines": lines}
	if w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, mismatch); w.Code != http.StatusBadRequest {
		t.Fatalf("mismatched lines = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	overflow := map[string]any{"ref": "INV-LINES-OVERFLOW", "tenant_id": tenant.ID, "currency": "USD", "lines": []map[string]any{
		{"description": "Overflow", "quantity": int64(1) << 62, "unit_amount_micro": 8},
	}}
	if w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, overflow); w.Code != http.StatusBadRequest {
		t.Fatalf("overflow lines = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	good := map[string]any{"ref": "INV-LINES-OK", "tenant_id": tenant.ID, "currency": "USD", "lines": lines}
	w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, good)
	if w.Code != http.StatusCreated {
		t.Fatalf("line total = %d, body=%s", w.Code, w.Body.String())
	}
	var inv Invoice
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	if inv.AmountMicro != 5000 || len(inv.Lines) != 1 || inv.Lines[0].AmountMicro != 5000 {
		t.Fatalf("invoice = %+v, want summed lines", inv)
	}
	if w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, good); w.Code != http.StatusConflict {
		t.Fatalf("duplicate ref = %d, want 409", w.Code)
	}
}

func TestManualInvoiceIDRAndUSD(t *testing.T) {
	a, tenant := testApp(t, nil)
	r := a.routes()

	// Omitted currency defaults to IDR; the current rate is frozen on creation.
	idrRef := "INV-IDR-DEFAULT"
	w := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, map[string]any{
		"ref": idrRef, "tenant_id": tenant.ID, "amount_micro": int64(80_000_000_000),
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create IDR invoice = %d, body=%s", w.Code, w.Body.String())
	}
	var idr Invoice
	if err := json.Unmarshal(w.Body.Bytes(), &idr); err != nil {
		t.Fatal(err)
	}
	if idr.Currency != invoiceCurrencyIDR || idr.AmountMicro != 80_000_000_000 ||
		idr.ExchangeRate != defaultIDRPerUSD || idr.CreditAmountMicro != 5_000_000 {
		t.Fatalf("IDR invoice = %+v, want 80B micro-IDR at %d -> 5M micro-USD", idr, defaultIDRPerUSD)
	}

	paid := doJSON(t, r, "POST", "/api/admin/invoices/"+idrRef+"/mark-paid", a.adminKey, nil)
	var paidRes struct {
		BalanceMicro int64 `json:"balance_micro"`
	}
	_ = json.Unmarshal(paid.Body.Bytes(), &paidRes)
	if paid.Code != http.StatusOK || paidRes.BalanceMicro != 240_000_000_000 {
		t.Fatalf("IDR mark-paid = %d %+v, want 240000000000", paid.Code, paidRes)
	}
	var ev BillingEvent
	external := fmt.Sprintf("credit:%d:invoice:%s", tenant.ID, idrRef)
	if err := a.db.Where("external_ref = ?", external).First(&ev).Error; err != nil {
		t.Fatal(err)
	}
	if ev.TokenCreditsMicro != 80_000_000_000 {
		t.Fatalf("invoice event = %+v, want 80B token credit micro", ev)
	}

	// An explicit rate is accepted and frozen independently of later config.
	customRef := "INV-IDR-CUSTOM"
	w = doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, map[string]any{
		"ref": customRef, "tenant_id": tenant.ID, "amount_micro": int64(20_000_000_000),
		"exchange_rate": 10000,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create custom-rate IDR invoice = %d, body=%s", w.Code, w.Body.String())
	}
	var custom Invoice
	_ = json.Unmarshal(w.Body.Bytes(), &custom)
	if custom.ExchangeRate != 10000 || custom.CreditAmountMicro != 2_000_000 {
		t.Fatalf("custom-rate invoice = %+v, want 10000 IDR/USD -> 2M micro-USD", custom)
	}

	// USD remains available and credits 1:1, ignoring any supplied rate.
	usdRef := "INV-USD-STILL-WORKS"
	w = doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, map[string]any{
		"ref": usdRef, "tenant_id": tenant.ID, "currency": "usd",
		"amount_micro": 2_000_000, "exchange_rate": 16000,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create USD invoice = %d, body=%s", w.Code, w.Body.String())
	}
	var usd Invoice
	_ = json.Unmarshal(w.Body.Bytes(), &usd)
	if usd.Currency != invoiceCurrencyUSD || usd.ExchangeRate != 1 || usd.CreditAmountMicro != 2_000_000 {
		t.Fatalf("USD invoice = %+v, want USD 1:1", usd)
	}
	paid = doJSON(t, r, "POST", "/api/admin/invoices/"+usdRef+"/mark-paid", a.adminKey, nil)
	_ = json.Unmarshal(paid.Body.Bytes(), &paidRes)
	if paid.Code != http.StatusOK || paidRes.BalanceMicro != 272_000_000_000 {
		t.Fatalf("USD mark-paid = %d %+v, want 272000000000", paid.Code, paidRes)
	}

	unsupported := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, map[string]any{
		"ref": "INV-BAD-CURRENCY", "tenant_id": tenant.ID, "currency": "EUR", "amount_micro": 1000,
	})
	if unsupported.Code != http.StatusBadRequest {
		t.Fatalf("unsupported currency = %d, want 400", unsupported.Code)
	}
	tiny := doJSON(t, r, "POST", "/api/admin/invoices", a.adminKey, map[string]any{
		"ref": "INV-TINY-IDR", "tenant_id": tenant.ID, "amount_micro": 1,
	})
	if tiny.Code != http.StatusBadRequest {
		t.Fatalf("unconvertible IDR amount = %d, want 400", tiny.Code)
	}
}

func TestOfficeEditTaskPinsModelAndJSONMode(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": `{"commands":[]}`}}},
			"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
		})
	}))
	t.Cleanup(srv.Close)

	a, tenant := testApp(t, []ModelConfig{
		{ID: "default-model", Kind: "chat", Provider: "openai"},
		{ID: "strong-model", Kind: "chat", Provider: "openai"},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	zero := 0.0
	a.cfg.Prompts["office_edit"] = PromptTemplate{
		System:      "plan edits",
		Model:       "strong-model",
		Temperature: &zero,
		NumCtx:      8192,
		NumPredict:  2048,
		Format:      "json",
	}
	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "default-model", "task": "office_edit",
		"messages": []map[string]string{{"role": "user", "content": "add a row"}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if got["model"] != "strong-model" {
		t.Fatalf("model = %v, want the task-pinned model", got["model"])
	}
	if temp, _ := got["temperature"].(float64); temp != 0 {
		t.Fatalf("temperature = %v, want 0", got["temperature"])
	}
	if mt, _ := got["max_tokens"].(float64); mt != 2048 {
		t.Fatalf("max_tokens = %v, want 2048", got["max_tokens"])
	}
	rf, _ := got["response_format"].(map[string]any)
	if rf["type"] != "json_object" {
		t.Fatalf("response_format = %v, want json_object", got["response_format"])
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("messages = %v, want the task system prompt injected", msgs)
	}
}

func TestToolChatAppliesTaskContextWindow(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []any{map[string]any{
					"function": map[string]any{"name": "search", "arguments": map[string]any{"q": "x"}},
				}},
			},
			"prompt_eval_count": 5002,
			"eval_count":        7,
			"done_reason":       "stop",
		})
	}))
	t.Cleanup(srv.Close)

	a, tenant := testApp(t, []ModelConfig{
		{ID: "qwen3:4b-instruct", Kind: "chat", Provider: "ollama"},
	})
	a.cfg.Providers["ollama"] = ProviderConfig{BaseURL: srv.URL, NumThreads: 4}
	temp := 0.2
	a.cfg.Prompts["rag_chat"] = PromptTemplate{
		System:      "You are Smart DMS.",
		Temperature: &temp,
		NumCtx:      12288,
		NumPredict:  2048,
	}
	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "qwen3:4b-instruct", "task": "rag_chat",
		"messages": []map[string]string{{"role": "user", "content": "find it"}},
		"tools": []map[string]any{{
			"type":     "function",
			"function": map[string]any{"name": "search", "description": "search", "parameters": map[string]any{"type": "object"}},
		}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if _, ok := got["tools"]; !ok {
		t.Fatalf("tools not forwarded: %v", got)
	}
	opts, _ := got["options"].(map[string]any)
	if ctx, _ := opts["num_ctx"].(float64); ctx != 12288 {
		t.Fatalf("num_ctx = %v, want the task's 12288 (body=%v)", opts["num_ctx"], got)
	}
	if np, _ := opts["num_predict"].(float64); np != 2048 {
		t.Fatalf("num_predict = %v, want 2048", opts["num_predict"])
	}
	if tempOut, _ := opts["temperature"].(float64); tempOut != 0.2 {
		t.Fatalf("temperature = %v, want 0.2", opts["temperature"])
	}
	if nt, _ := opts["num_thread"].(float64); nt != 4 {
		t.Fatalf("num_thread = %v, want the provider's configured 4 (body=%v)", opts["num_thread"], got)
	}
}

func TestEmbedMetersInput(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{
		{ID: "emb", Kind: "embed", Provider: "openai", Price1MInMicro: 100000},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	w := doJSON(t, a.routes(), "POST", "/v1/embeddings", tenant.Key, map[string]any{
		"model": "emb", "input": []string{"a", "b", "c"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var cur Tenant
	a.db.First(&cur, tenant.ID)
	// 3 inputs * 10 tokens * 0.10 = 3 micro
	want := int64(160_000_000_000 - 48_000)
	if cur.BalanceTokenMicro != want {
		t.Fatalf("balance = %d, want %d", cur.BalanceTokenMicro, want)
	}
}

func TestAuthAndBalanceEnforcement(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{
		{ID: "gpt-mini", Kind: "chat", Provider: "openai"},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}

	if w := doJSON(t, a.routes(), "GET", "/v1/models", "wrong-key", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad key status = %d", w.Code)
	}
	a.db.Model(&Tenant{}).Where("id = ?", tenant.ID).UpdateColumn("balance", 0)
	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "gpt-mini", "messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("zero-balance status = %d, want 402", w.Code)
	}
}

func TestModelsAndTenant(t *testing.T) {
	a, tenant := testApp(t, []ModelConfig{
		{ID: "c1", Kind: "chat", Provider: "openai", Price1MInMicro: 100},
		{ID: "e1", Kind: "embed", Provider: "openai"},
	})
	w := doJSON(t, a.routes(), "GET", "/v1/models", tenant.Key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("models status = %d", w.Code)
	}
	var body struct {
		Data []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if len(body.Data) != 2 || body.Data[0].ID != "c1" || body.Data[0].Kind != "chat" {
		t.Fatalf("models = %+v", body.Data)
	}
	w = doJSON(t, a.routes(), "GET", "/api/tenant", tenant.Key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("tenant status = %d", w.Code)
	}
	var tv struct {
		BalanceMicro int64 `json:"balance_micro"`
		BalanceTokenMicro int64 `json:"balance_token_micro"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &tv)
	if tv.BalanceTokenMicro != 160_000_000_000 {
		t.Fatalf("tenant balance token micro = %d", tv.BalanceTokenMicro)
	}
}

func TestTokenPurchaseLegacyRoute(t *testing.T) {
	a, tenant := testApp(t, nil)
	w := doJSON(t, a.routes(), "POST", "/api/admin/topup", "admin-key", map[string]any{
		"key": tenant.Key, "amount_micro": 5_000_000, "idempotency_key": "legacy-1",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("token purchase status = %d body=%s", w.Code, w.Body.String())
	}
	var cur Tenant
	a.db.First(&cur, tenant.ID)
	if cur.BalanceTokenMicro != 240_000_000_000 {
		t.Fatalf("balance = %d, want 240000000000", cur.BalanceTokenMicro)
	}
	if w := doJSON(t, a.routes(), "POST", "/api/admin/token-purchases", "bad-admin", map[string]any{
		"key": tenant.Key, "amount_micro": 1, "idempotency_key": "bad-1",
	}); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad admin key status = %d", w.Code)
	}
}

func TestCORS(t *testing.T) {
	a, tenant := testApp(t, nil)
	setTenantOrigins(t, a, tenant, []string{"http://app.local"})

	// Allowed origin gets CORS headers.
	req := httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Header.Set("Origin", "http://app.local")
	req.Header.Set("X-API-Key", tenant.Key)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("allowed origin status = %d", w.Code)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "http://app.local" {
		t.Fatalf("allow-origin = %q", w.Header().Get("Access-Control-Allow-Origin"))
	}

	// Disallowed origin is rejected.
	req = httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Header.Set("Origin", "http://evil.local")
	req.Header.Set("X-API-Key", tenant.Key)
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disallowed origin status = %d", w.Code)
	}

	// Server-to-server (no Origin) always passes, with a valid x-api-key.
	req = httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Header.Set("X-API-Key", tenant.Key)
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("no-origin status = %d", w.Code)
	}
}

func TestAuthViaXAPIKey(t *testing.T) {
	a, tenant := testApp(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Header.Set("X-API-Key", tenant.Key)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("x-api-key status = %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing key status = %d", w.Code)
	}
}

func TestTenantShowsSubscription(t *testing.T) {
	a, tenant := testApp(t, nil)
	w := doJSON(t, a.routes(), "GET", "/api/tenant", tenant.Key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("tenant status = %d", w.Code)
	}
	var tv struct {
		Subscription *struct {
			Name                string `json:"name"`
			MonthlyInputTokens  int64  `json:"monthly_input_tokens"`
			MonthlyOutputTokens int64  `json:"monthly_output_tokens"`
		} `json:"subscription"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &tv)
	if tv.Subscription == nil || tv.Subscription.Name != "Test Plan" ||
		tv.Subscription.MonthlyInputTokens != 1000 || tv.Subscription.MonthlyOutputTokens != 500 {
		t.Fatalf("subscription = %+v", tv.Subscription)
	}
}

func TestLegacyAllotmentNotEnforced(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{
		{ID: "gpt-mini", Kind: "chat", Provider: "openai"},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	// AI-credits model: legacy monthly token allotments are reporting-only and must not block.
	a.db.Model(&Subscription{}).Where("id = ?", *tenant.SubscriptionID).
		UpdateColumn("monthly_input_tokens", 1)
	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "gpt-mini", "messages": []map[string]string{{"role": "user", "content": "hello world this is longer than one token"}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
}

func TestAllotmentUnlimited(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{
		{ID: "gpt-mini", Kind: "chat", Provider: "openai"},
	})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	a.db.Model(&Subscription{}).Where("id = ?", *tenant.SubscriptionID).
		UpdateColumn("monthly_input_tokens", 0) // unlimited
	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{
		"model": "gpt-mini", "messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("unlimited status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
}

func TestAdminSubscriptionsCRUD(t *testing.T) {
	a, _ := testApp(t, nil)
	routes := a.routes()
	if w := doJSON(t, routes, "GET", "/api/admin/subscriptions", "bad", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad admin key status = %d", w.Code)
	}
	w := doJSON(t, routes, "POST", "/api/admin/subscriptions", "admin-key", map[string]any{
		"name": "Pro", "monthly_input_tokens": 1000000, "monthly_output_tokens": 500000,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", w.Code, w.Body.String())
	}
	var created struct {
		ID uint `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	w = doJSON(t, routes, "PUT", "/api/admin/subscriptions/"+itoa(created.ID), "admin-key", map[string]any{
		"monthly_input_tokens": 2000000,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", w.Code, w.Body.String())
	}
	w = doJSON(t, routes, "DELETE", "/api/admin/subscriptions/"+itoa(created.ID), "admin-key", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("delete status = %d body=%s", w.Code, w.Body.String())
	}
}

func TestAdminTenantsCRUD(t *testing.T) {
	a, _ := testApp(t, nil)
	routes := a.routes()
	w := doJSON(t, routes, "POST", "/api/admin/tenants", "admin-key", map[string]any{
		"name": "Acme", "key": "acme-key-1", "balance_micro": 5_000_000,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create tenant status = %d body=%s", w.Code, w.Body.String())
	}
	var created struct {
		ID uint `json:"id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	w = doJSON(t, routes, "GET", "/api/admin/tenants", "admin-key", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d", w.Code)
	}
	w = doJSON(t, routes, "POST", "/api/admin/tenants/"+itoa(created.ID)+"/token-purchases", "admin-key", map[string]any{
		"amount_micro": 2_000_000, "idempotency_key": "purchase-1",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("token purchase status = %d body=%s", w.Code, w.Body.String())
	}
	var top struct {
		Balance int64 `json:"balance_micro"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &top)
	if top.Balance != 112_000_000_000 {
		t.Fatalf("balance after token purchase = %d", top.Balance)
	}
	w = doJSON(t, routes, "PUT", "/api/admin/tenants/"+itoa(created.ID), "admin-key", map[string]any{
		"enabled": false,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("update tenant status = %d body=%s", w.Code, w.Body.String())
	}
}

func TestTenantKeyReveal(t *testing.T) {
	a, tenant := testApp(t, nil)
	routes := a.routes()
	path := "/api/admin/tenants/" + itoa(tenant.ID) + "/key"

	// Admin can read the stored key again (needed to re-share it).
	w := doJSON(t, routes, "GET", path, "admin-key", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("reveal key status = %d body=%s", w.Code, w.Body.String())
	}
	var got struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
		Key  string `json:"key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Key != "tenant-key-1" || got.ID != tenant.ID || got.Name != "Test" {
		t.Fatalf("unexpected reveal payload: %+v", got)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache-control = %q", cc)
	}

	// Tenant keys must not be enough to read another tenant's credential.
	if w := doJSON(t, routes, "GET", path, tenant.Key, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("tenant key must not reveal keys, status = %d", w.Code)
	}
}

func TestConsoleServed(t *testing.T) {
	a, _ := testApp(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/console", nil)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("console status = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("content-type = %q", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("console cache-control = %q", cc)
	}

	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/billing-docs.html", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("billing-docs status = %d", w.Code)
	}
}

func TestSameOriginCORS(t *testing.T) {
	a, tenant := testApp(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://localhost:8091")
	req.Header.Set("X-API-Key", tenant.Key)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("same-origin status = %d", w.Code)
	}
}

func TestWildcardCORS(t *testing.T) {
	a, tenant := testApp(t, nil)
	setTenantOrigins(t, a, tenant, []string{"*"}) // any origin allowed; key still required
	for _, origin := range []string{"http://app.local", "http://evil.example:3000"} {
		req := httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
		req.Host = "localhost:8091"
		req.Header.Set("Origin", origin)
		req.Header.Set("X-API-Key", tenant.Key)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("origin %s status = %d", origin, w.Code)
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Fatalf("origin %s allow-origin = %q", origin, got)
		}
	}

	// Wildcard must NOT bypass the key requirement.
	req := httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://app.local")
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("keyless status = %d, want 401", w.Code)
	}
}

// TestCORSPreflight verifies a browser preflight (OPTIONS) is answered even
// though it carries no API key — the key only exists on the actual request
// that follows, which is where origin enforcement happens.
func TestCORSPreflight(t *testing.T) {
	a, _ := testApp(t, nil)
	req := httptest.NewRequest(http.MethodOptions, "/api/tenant", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://unlisted.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "http://unlisted.example" {
		t.Fatalf("preflight allow-origin = %q", got)
	}
}

// setTenantOrigins writes a tenant's allowed_origins column directly, mirroring
// the handlers' explicit JSON encoding (GORM's Update/UpdateColumn do not apply
// the field serializer).
func setTenantOrigins(t *testing.T, a *app, tenant *Tenant, origins []string) {
	t.Helper()
	b, _ := json.Marshal(origins)
	if err := a.db.Model(tenant).UpdateColumn("allowed_origins", string(b)).Error; err != nil {
		t.Fatal(err)
	}
}

// TestActiveTenantOriginCORS verifies that the tenants table is the single
// source of truth: origins of enabled tenants are allowed (including keyless
// public probes), disabled tenants' origins are dropped immediately, and there
// is no separate global list to configure.
func TestActiveTenantOriginCORS(t *testing.T) {
	a, tenant := testApp(t, nil)
	setTenantOrigins(t, a, tenant, []string{"http://app-a.local"})

	// The tenant's origin works with a key and on the public /healthz probe
	// without one — the latter is why CORS must be DB-driven, not key-driven.
	for _, tc := range []struct {
		path string
		key  string
	}{
		{"/api/tenant", tenant.Key},
		{"/healthz", ""},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Host = "localhost:8091"
		req.Header.Set("Origin", "http://app-a.local")
		if tc.key != "" {
			req.Header.Set("X-API-Key", tc.key)
		}
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: allowed origin status = %d", tc.path, w.Code)
		}
	}

	// An unlisted origin is rejected even with a valid key.
	req := httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://evil.local")
	req.Header.Set("X-API-Key", tenant.Key)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unlisted origin status = %d, want 403", w.Code)
	}

	// Another ACTIVE tenant's origin is allowed automatically — configuring it
	// once on that tenant is all the operator has to do.
	other := Tenant{Name: "B", Key: "tenant-key-B", Enabled: true, AllowedOrigins: []string{"http://app-b.local"}}
	if err := a.db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://app-b.local")
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("second active tenant origin status = %d", w.Code)
	}

	// Disabling that tenant drops its origins with no restart or second edit.
	if err := a.db.Model(&other).UpdateColumn("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://app-b.local")
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disabled tenant origin status = %d, want 403", w.Code)
	}

	// Tenant-level "*" permits any origin (key still gates protected routes).
	setTenantOrigins(t, a, tenant, []string{"*"})
	req = httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://anywhere.example")
	req.Header.Set("X-API-Key", tenant.Key)
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tenant wildcard status = %d", w.Code)
	}
}

// TestKeylessHealthFromTenantOrigin is the dev-server regression: the tenant SPA
// on :8080 probes the gateway on :8091 of the same host. Different ports make it
// cross-origin, and the probe is public (no key), so only the tenant's DB row
// can authorize it.
func TestKeylessHealthFromTenantOrigin(t *testing.T) {
	a, tenant := testApp(t, nil)
	setTenantOrigins(t, a, tenant, []string{"http://100.120.160.53:8080"})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "100.120.160.53:8091"
	req.Header.Set("Origin", "http://100.120.160.53:8080")
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("health probe status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "http://100.120.160.53:8080" {
		t.Fatalf("allow-origin = %q", got)
	}
}

// TestAdminTenantCORS verifies the GET/PUT per-tenant origin endpoints exposed
// to the vendor console.
func TestAdminTenantCORS(t *testing.T) {
	a, tenant := testApp(t, nil)

	// Not authenticated without the admin key.
	req := httptest.NewRequest(http.MethodPut, "/api/admin/tenants/"+itoa(tenant.ID)+"/cors-origins", nil)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("keyless admin status = %d, want 401", w.Code)
	}

	// PUT replaces the tenant list and reports the merged effective list.
	rr := doJSON(t, a.routes(), "PUT", "/api/admin/tenants/"+itoa(tenant.ID)+"/cors-origins", "admin-key", map[string]any{
		"origins": []string{"http://app-a.local", "", "  http://app-b.local "},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT status = %d: %s", rr.Code, rr.Body.String())
	}
	var put struct {
		Origins   []string `json:"origins"`
		Effective []string `json:"effective_origin"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &put); err != nil {
		t.Fatal(err)
	}
	if len(put.Origins) != 2 || put.Origins[0] != "http://app-a.local" || put.Origins[1] != "http://app-b.local" {
		t.Fatalf("stored origins = %v", put.Origins)
	}
	// The effective list is derived from the tenants table, not global config.
	if len(put.Effective) != 2 || put.Effective[0] != "http://app-a.local" || put.Effective[1] != "http://app-b.local" {
		t.Fatalf("effective_origin = %v", put.Effective)
	}

	// GET reflects the tenant list and effective merge.
	rr = doJSON(t, a.routes(), "GET", "/api/admin/tenants/"+itoa(tenant.ID)+"/cors-origins", "admin-key", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rr.Code)
	}
	var got struct {
		Origins []string `json:"origins"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Origins) != 2 || got.Origins[0] != "http://app-a.local" {
		t.Fatalf("GET origins = %v", got.Origins)
	}

	// The saved per-tenant list actually grants a cross-origin call.
	req = httptest.NewRequest(http.MethodGet, "/api/tenant", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://app-b.local")
	req.Header.Set("X-API-Key", tenant.Key)
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("saved origin call status = %d", w.Code)
	}

	// The same origin also permits a keyless public health probe.
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://app-b.local")
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("keyless health probe status = %d", w.Code)
	}

	// Disabling the tenant drops its origins from the effective list at once.
	if err := a.db.Model(tenant).UpdateColumn("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "localhost:8091"
	req.Header.Set("Origin", "http://app-b.local")
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disabled tenant health probe status = %d, want 403", w.Code)
	}
}

func itoa(n uint) string {
	return strconv.FormatUint(uint64(n), 10)
}

func TestAdminOKRejectsEmptyKey(t *testing.T) {
	a := &app{adminKey: ""}
	req := httptest.NewRequest(http.MethodPost, "/v1/agent/edit", nil)
	req.Header.Set("X-API-Key", "")
	if a.adminOK(req) {
		t.Fatal("empty admin key must not authorize a request")
	}
}

func TestAgentEditRequiresAuth(t *testing.T) {
	a, _ := testApp(t, []ModelConfig{{ID: "gpt-mini", Kind: "chat", Provider: "openai"}})
	w := doJSON(t, a.routes(), "POST", "/v1/agent/edit", "", map[string]any{
		"command": "view", "doc_path": "/tmp/nope.docx",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
}

func TestAgentEditInlineBatchSavesChanges(t *testing.T) {
	bin, err := exec.LookPath("officecli")
	if err != nil {
		if _, statErr := os.Stat("./officecli"); statErr != nil {
			t.Skip("officecli binary not available")
		}
		bin = "./officecli"
	}
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "sample.docx")
	if out, err := exec.Command(bin, "create", srcPath, "--json").CombinedOutput(); err != nil {
		t.Skipf("officecli create failed: %v (%s)", err, out)
	}
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}

	a, tenant := testApp(t, []ModelConfig{{ID: "gpt-mini", Kind: "chat", Provider: "openai"}})
	w := doJSON(t, a.routes(), "POST", "/v1/agent/edit", tenant.Key, map[string]any{
		"command":        "batch",
		"commands":       []map[string]any{{"command": "add", "parent": "/body", "type": "paragraph", "props": map[string]any{"text": "Hello from batch"}}},
		"filename":       "sample.docx",
		"content_b64":    base64.StdEncoding.EncodeToString(raw),
		"return_content": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ContentB64 string `json:"content_b64"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	updated, err := base64.StdEncoding.DecodeString(resp.ContentB64)
	if err != nil || len(updated) == 0 {
		t.Fatalf("bad updated content: %v", err)
	}

	// Re-open the returned bytes to prove the batch was flushed to disk before
	// the temp workspace was removed.
	outPath := filepath.Join(dir, "updated.docx")
	if err := os.WriteFile(outPath, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	view, err := exec.Command(bin, "view", outPath, "annotated", "--json").Output()
	if err != nil {
		t.Fatalf("officecli view: %v", err)
	}
	var parsed struct {
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(view, &parsed); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains([]byte(parsed.Data.Content), []byte("Hello from batch")) {
		t.Fatalf("updated document does not contain the batch edit: %q", parsed.Data.Content)
	}
}

func TestAgentEditInlineBytes(t *testing.T) {
	bin, err := exec.LookPath("officecli")
	if err != nil {
		// go test runs in the package dir; the committed binary is not on PATH.
		if _, statErr := os.Stat("./officecli"); statErr != nil {
			t.Skip("officecli binary not available")
		}
		bin = "./officecli"
	}
	dir := t.TempDir()
	docPath := filepath.Join(dir, "sample.docx")
	if out, err := exec.Command(bin, "create", docPath, "--json").CombinedOutput(); err != nil {
		t.Skipf("officecli create failed: %v (%s)", err, out)
	}
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatal(err)
	}

	a, tenant := testApp(t, []ModelConfig{{ID: "gpt-mini", Kind: "chat", Provider: "openai"}})
	w := doJSON(t, a.routes(), "POST", "/v1/agent/edit", tenant.Key, map[string]any{
		"command":        "view",
		"args":           []string{"annotated"},
		"filename":       "sample.docx",
		"content_b64":    base64.StdEncoding.EncodeToString(raw),
		"return_content": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ContentB64 string          `json:"content_b64"`
		Output     json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ContentB64 == "" {
		t.Fatal("expected updated content_b64")
	}
	if _, err := base64.StdEncoding.DecodeString(resp.ContentB64); err != nil {
		t.Fatalf("content_b64 is not valid base64: %v", err)
	}
	if len(resp.Output) == 0 {
		t.Fatal("expected officecli output")
	}
}


func TestPostpaidOverageAllowsWithinCreditLimitAndInvoicesOnce(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{{ID: "gpt-mini", Kind: "chat", Provider: "openai", Price1MInMicro: 1_000_000, Price1MOutMicro: 2_000_000}})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	sub := Subscription{Name: "Postpaid", MonthlyInputTokens: 1, MonthlyOutputTokens: 0, BillingMode: billingModePostpaidOverage, OverageCreditLimitMicro: 1_000_000}
	if err := a.db.Create(&sub).Error; err != nil { t.Fatal(err) }
	if err := a.db.Model(&Tenant{}).Where("id = ?", tenant.ID).Updates(map[string]any{"subscription_id": sub.ID, "balance": 0}).Error; err != nil { t.Fatal(err) }
	a.db.First(tenant, tenant.ID)

	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{"model": "gpt-mini", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if w.Code != http.StatusOK { t.Fatalf("status=%d body=%s", w.Code, w.Body.String()) }
	var rec UsageRecord
	if err := a.db.Where("tenant_id = ?", tenant.ID).First(&rec).Error; err != nil { t.Fatal(err) }
	if rec.ChargeStatus != chargeStatusPostpaid { t.Fatalf("charge_status=%s want postpaid", rec.ChargeStatus) }
	if rec.BillingBucket != billingBucketOverage { t.Fatalf("bucket=%s want overage", rec.BillingBucket) }
	if rec.CostMicro != 0 || rec.AttemptedCostMicro <= 0 { t.Fatalf("unexpected costs %+v", rec) }

	// generate overage invoice for current month
	period := time.Now().UTC().Format("2006-01")
	w = doJSON(t, a.routes(), "POST", "/api/admin/invoices/generate-overage", "admin-key", map[string]any{"period": period, "tenant_id": tenant.ID})
	if w.Code != http.StatusOK { t.Fatalf("generate status=%d body=%s", w.Code, w.Body.String()) }
	var gen struct{ Data []Invoice `json:"data"` }
	_ = json.Unmarshal(w.Body.Bytes(), &gen)
	if len(gen.Data) != 1 { t.Fatalf("expected 1 invoice, got %+v", gen) }
	inv := gen.Data[0]
	if inv.Kind != invoiceKindOverage { t.Fatalf("kind=%s", inv.Kind) }
	if inv.SettlementAmountMicro <= 0 { t.Fatalf("settlement=%d", inv.SettlementAmountMicro) }

	w = doJSON(t, a.routes(), "POST", "/api/admin/invoices/generate-overage", "admin-key", map[string]any{"period": period, "tenant_id": tenant.ID})
	if w.Code != http.StatusOK { t.Fatalf("regen status=%d body=%s", w.Code, w.Body.String()) }
	var count int64
	a.db.Model(&Invoice{}).Where("ref = ?", inv.Ref).Count(&count)
	if count != 1 { t.Fatalf("invoice count=%d want 1", count) }

	// mark paid settles debt, does not credit prepaid balance
	before := a.tenantBalanceByID(tenant.ID)
	w = doJSON(t, a.routes(), "POST", "/api/admin/invoices/"+inv.Ref+"/mark-paid", "admin-key", map[string]any{"transaction_id":"tx-ovg"})
	if w.Code != http.StatusOK { t.Fatalf("mark-paid status=%d body=%s", w.Code, w.Body.String()) }
	after := a.tenantBalanceByID(tenant.ID)
	if after != before { t.Fatalf("balance changed by settlement: before=%d after=%d", before, after) }
	var ev BillingEvent
	if err := a.db.Where("external_ref = ?", fmt.Sprintf("credit:%d:invoice:%s", tenant.ID, inv.Ref)).First(&ev).Error; err != nil { t.Fatal(err) }
	if ev.Kind != billingKindDebtSettlement { t.Fatalf("event kind=%s want debt_settlement", ev.Kind) }
}

func TestPrepaidIgnoresLegacyTokenAllotment(t *testing.T) {
	srv := fakeOpenAI(t)
	a, tenant := testApp(t, []ModelConfig{{ID: "gpt-mini", Kind: "chat", Provider: "openai"}})
	a.cfg.Providers["openai"] = ProviderConfig{BaseURL: srv.URL, APIKeyEnv: "X"}
	a.db.Model(&Subscription{}).Where("id = ?", *tenant.SubscriptionID).Update("monthly_input_tokens", 1)
	w := doJSON(t, a.routes(), "POST", "/v1/chat/completions", tenant.Key, map[string]any{"model": "gpt-mini", "messages": []map[string]string{{"role": "user", "content": "hello world"}}})
	if w.Code != http.StatusOK { t.Fatalf("status=%d body=%s want 200 (legacy allotment should not block AI-credits model)", w.Code, w.Body.String()) }
}
