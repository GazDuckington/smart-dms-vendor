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
	"gorm.io/gorm/clause"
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
	db        *gorm.DB
	cfg       *Config
	adminKey  string
	idrPerUSD int64 // operator-set IDR per 1 USD for manual IDR invoices
	// trustedHost is the canonical host (host:port) the gateway is served on.
	// When set, the same-origin CORS shortcut compares the request Origin
	// against this value instead of the client-supplied Host header, which
	// closes a host-header-injection bypass of per-tenant origin lists. Empty
	// means "fall back to r.Host" (dev/test default).
	trustedHost string
	mu          sync.Mutex // serializes balance mutations

	// reservations are in-flight spend holds. They are not debited yet, but
	// they reduce the balance available to new calls so concurrent requests
	// cannot all pass the affordability check against the same credit.
	reservations map[uint64]spendReservation
	reserveSeq   uint64

	webhooks *WebhookService
}

type spendReservation struct {
	tenantID uint
	cost     int64
	source   string // prepaid | postpaid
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

// cors wraps every route: it reflects any browser Origin (a "loose" CORS
// header policy) and lets the tenants table decide which requests are actually
// served. Server-to-server calls (the DMS backend) have no Origin header and
// pass through untouched. Same-origin requests (the gateway's own admin console
// served from this same host:port) are always allowed.
//
// A browser preflight (OPTIONS) never carries the X-API-Key header, so origin
// enforcement happens on the actual request behind it. Preflights are answered
// generically; the GET/POST that follows is what originAllowed checks.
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

// activeTenantOrigins returns the union of browser origins configured on all
// ENABLED tenants. The tenants table is the single source of truth for CORS:
// adding an origin to a tenant (and keeping the tenant active) automatically
// allows it — there is no second global allow-list to keep in sync. Disabled
// tenants' origins are excluded immediately, with no cache to invalidate.
//
// The list is read per request instead of cached: tenant updates take effect
// at once and the table is tiny. On a DB error the caller fails closed.
func (a *app) activeTenantOrigins() []string {
	var tenants []Tenant
	if err := a.db.Where("enabled = ?", true).Find(&tenants).Error; err != nil {
		log.Printf("cors: load active tenant origins: %v", err)
		return nil
	}
	lists := make([][]string, 0, len(tenants))
	for _, t := range tenants {
		lists = append(lists, t.AllowedOrigins)
	}
	return mergeUnique(lists...)
}

// originAllowed reports whether a browser Origin may call the gateway. An
// origin is allowed when it belongs to any active tenant (keyless public
// probes such as /healthz are covered too) or when it is the gateway's own
// origin (embedded console). API keys still gate every endpoint: CORS never
// grants access by itself and responses never set credentials.
func (a *app) originAllowed(r *http.Request, origin string) bool {
	if listAllows(a.activeTenantOrigins(), origin) {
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
	errUnauthorized    = fmt.Errorf("invalid tenant key")
	errForbidden       = fmt.Errorf("tenant disabled")
	errNoBalance       = fmt.Errorf("insufficient balance")
	errAlreadyCredited = fmt.Errorf("payment reference already credited")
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

// monthBillingUsage adds the unpaid/attempted picture used by billing reports.
// CostMicro stays the amount actually debited; attempted_cost_micro and unpaid
// calls expose work that was delivered but could not be charged.
func (a *app) monthBillingUsage(t *Tenant) (in, out, cost, attempted, unpaid int64) {
	monthStart := time.Now().UTC()
	monthStart = time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
	a.db.Model(&UsageRecord{}).
		Select("COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), "+
			"COALESCE(SUM(cost_micro),0), COALESCE(SUM(attempted_cost_micro),0), "+
			"COALESCE(SUM(CASE WHEN charge_status <> 'paid' THEN 1 ELSE 0 END),0)").
		Where("tenant_id = ? AND created_at >= ?", t.ID, monthStart).
		Row().Scan(&in, &out, &cost, &attempted, &unpaid)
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

// checkAllotment is intentionally non-blocking in the AI-credits model.
// Legacy monthly input/output token allotments are retained for reporting only;
// prepaid balance and postpaid credit limits are the enforcement gates.
func (a *app) checkAllotment(t *Tenant, in int64) error {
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

// chargeMicro is the single pricing rule used by both the pre-flight check and
// the post-call meter. Prices are micro-USD per 1M tokens; a non-free call that
// truncates to zero still costs 1 micro, while a price-0 model stays free.
func chargeMicro(m *ModelConfig, in, out int64) int64 {
	raw := in*m.Price1MInMicro + out*m.Price1MOutMicro
	cost := raw / 1_000_000
	if cost == 0 && raw > 0 {
		cost = 1
	}
	return cost
}

func (a *app) tokenCreditsMicro(usdMicro int64) int64 {
	if usdMicro <= 0 { return 0 }
	c := usdMicro * a.idrPerUSD
	if c <= 0 { return 1 }
	return c
}

func (a *app) billingMode(t *Tenant) string {
	sub := a.subscriptionFor(t)
	if sub == nil || strings.TrimSpace(sub.BillingMode) == "" {
		return billingModePrepaid
	}
	mode := strings.TrimSpace(sub.BillingMode)
	if mode == billingModePostpaidOverage {
		return billingModePostpaidOverage
	}
	return billingModePrepaid
}

func (a *app) overageCreditLimit(t *Tenant) int64 {
	if t.OverageCreditLimitMicro != nil {
		if *t.OverageCreditLimitMicro < 0 {
			return 0
		}
		return *t.OverageCreditLimitMicro
	}
	sub := a.subscriptionFor(t)
	if sub == nil || sub.OverageCreditLimitMicro < 0 {
		return 0
	}
	return sub.OverageCreditLimitMicro
}

func (a *app) unbilledPostpaidMicro(t *Tenant) int64 { return a.unbilledPostpaidTokenMicro(t) }

func (a *app) unbilledPostpaidTokenMicro(t *Tenant) int64 {
	var total int64
	a.db.Model(&UsageRecord{}).
		Select("COALESCE(SUM(CASE WHEN token_credits_micro > 0 THEN token_credits_micro ELSE (attempted_cost_micro - cost_micro) * ?, 0 END),0)", a.idrPerUSD).
		Where("tenant_id = ? AND charge_status = ? AND billed_invoice_id IS NULL", t.ID, chargeStatusPostpaid).
		Scan(&total)
	if total < 0 { return 0 }
	return total
}

func (a *app) overageCreditLimitTokenMicro(t *Tenant) int64 {
	if t.OverageCreditLimitTokenMicro != nil && *t.OverageCreditLimitTokenMicro > 0 { return *t.OverageCreditLimitTokenMicro }
	if sub := a.subscriptionFor(t); sub != nil && sub.OverageCreditLimitTokenMicro > 0 { return sub.OverageCreditLimitTokenMicro }
	legacy := a.overageCreditLimit(t)
	if legacy <= 0 { return 0 }
	return legacy * a.idrPerUSD
}

// reserveSpend atomically checks the tenant's *available* balance (DB balance
// minus in-flight prepaid reservations) and records a hold for the estimated
// worst-case cost. For postpaid_overage tenants, if prepaid balance cannot
// cover the request but unbilled+in-flight postpaid debt is within the credit
// limit, the hold is recorded as postpaid. The hold is released by meter().
func (a *app) reserveSpend(t *Tenant, m *ModelConfig, in, out int64) (uint64, error) {
	cost := a.tokenCreditsMicro(chargeMicro(m, in, out))
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.reservations == nil { a.reservations = make(map[uint64]spendReservation) }
	var heldPrepaid, heldPostpaid int64
	for _, r := range a.reservations {
		if r.tenantID != t.ID { continue }
		if r.source == chargeStatusPostpaid { heldPostpaid += r.cost } else { heldPrepaid += r.cost }
	}
	available := a.tenantBalanceByID(t.ID) - heldPrepaid
	if available < 0 { available = 0 }
	if available <= 0 && a.billingMode(t) != billingModePostpaidOverage { return 0, errNoBalance }
	source := "prepaid"
	if cost > available {
		if a.billingMode(t) != billingModePostpaidOverage {
			return 0, fmt.Errorf("insufficient token credits: need %d, have %d available", cost, available)
		}
		limit := a.overageCreditLimitTokenMicro(t)
		unbilled := a.unbilledPostpaidTokenMicro(t)
		if limit <= 0 || unbilled+heldPostpaid+cost > limit {
			if available <= 0 { return 0, errNoBalance }
			return 0, fmt.Errorf("insufficient token credits/overage limit: need %d, prepaid available %d, postpaid limit %d, unbilled %d", cost, available, limit, unbilled+heldPostpaid)
		}
		source = chargeStatusPostpaid
	}
	a.reserveSeq++
	a.reservations[a.reserveSeq] = spendReservation{tenantID: t.ID, cost: cost, source: source}
	return a.reserveSeq, nil
}

// releaseSpend drops a hold when a provider call fails before metering.
func (a *app) releaseSpend(id uint64) {
	if id == 0 {
		return
	}
	a.mu.Lock()
	delete(a.reservations, id)
	a.mu.Unlock()
}

// Billing events carry a caller-supplied idempotency key. The unique index in
// billing_events is the real guard; ON CONFLICT DO NOTHING keeps a retry from
// aborting a Postgres transaction or looking like a server error.
const (
	billingKindTokenPurchase     = "token_purchase"
	billingKindProof             = "payment_proof"
	billingKindInvoice           = "invoice"
	billingKindDebtSettlement    = "debt_settlement"
	billingKindSubscriptionCredit = "subscription_credit"

	billingStatusPending  = "pending"
	billingStatusCredited = "credited"

	invoiceStatusDraft = "draft"
	invoiceStatusSent  = "sent"
	invoiceStatusPaid  = "paid"
	invoiceStatusVoid  = "void"

	invoiceCurrencyIDR = "IDR"
	invoiceCurrencyUSD = "USD"

	invoiceKindManual       = "manual"
	invoiceKindOverage      = "overage"
	invoiceKindSubscription = "subscription"

	billingModePrepaid         = "prepaid"
	billingModePostpaidOverage = "postpaid_overage"

	chargeStatusPaid         = "paid"
	chargeStatusPostpaid     = "postpaid"
	chargeStatusInsufficient = "insufficient"

	billingBucketIncluded     = "included"
	billingBucketPrepaid      = "prepaid"
	billingBucketOverage      = "overage"
	billingBucketInsufficient = "insufficient"
)

// Invoice refs become URL path segments and printable document numbers, so keep
// them short, readable and free of characters that need escaping.
var invoiceRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{2,127}$`)

// generatedInvoiceRef produces a readable, URL-safe ref when the operator
// leaves the field blank. The random suffix keeps same-second creations apart;
// the DB check in autoInvoiceRef handles the remaining collision risk.
func generatedInvoiceRef() string {
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Sprintf("INV-%d", time.Now().UTC().UnixNano())
	}
	return fmt.Sprintf("INV-%s-%s", time.Now().UTC().Format("20060102-150405"), base64.RawURLEncoding.EncodeToString(suffix))
}

// autoInvoiceRef returns a generated ref that is not already in use.
func (a *app) autoInvoiceRef() (string, error) {
	for i := 0; i < 10; i++ {
		ref := generatedInvoiceRef()
		var existing Invoice
		err := a.db.Where("ref = ?", ref).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ref, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not generate a unique invoice ref")
}

// creditEventTx inserts a unique credited event and adds its amount to the
// tenant inside the caller's transaction. A repeated external ref is a no-op,
// so retried token purchases, payment notifications and invoice payments cannot credit
// twice. The caller holds a.mu when it opens that transaction.
func (a *app) creditEventTx(tx *gorm.DB, tenantID uint, externalRef, kind string, amount int64, extra BillingEvent) (BillingEvent, bool, error) {
	if strings.TrimSpace(externalRef) == "" { return BillingEvent{}, false, errors.New("missing billing idempotency key") }
	tokenCredits := extra.TokenCreditsMicro
	if tokenCredits <= 0 && amount > 0 { tokenCredits = amount * a.idrPerUSD }
	if amount <= 0 && tokenCredits <= 0 { return BillingEvent{}, false, errors.New("amount_micro or token_credits_micro must be positive") }
	now := time.Now().UTC()
	ev := BillingEvent{ExternalRef: externalRef, TenantID: tenantID, Kind: kind, AmountMicro: amount, TokenCreditsMicro: tokenCredits, Currency: extra.Currency, Status: billingStatusCredited, InvoiceRef: extra.InvoiceRef, TransactionID: extra.TransactionID, ProofURL: extra.ProofURL, Note: extra.Note, CreditedAt: &now}
	if ev.Currency == "" { ev.Currency = "IDR" }
	insert := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "external_ref"}}, DoNothing: true}).Create(&ev)
	if insert.Error != nil { return BillingEvent{}, false, insert.Error }
	if insert.RowsAffected == 0 {
		var existing BillingEvent
		if err := tx.Where("external_ref = ?", externalRef).First(&existing).Error; err != nil { return BillingEvent{}, false, err }
		return existing, false, nil
	}
	res := tx.Model(&Tenant{}).Where("id = ?", tenantID).Updates(map[string]any{
		"balance_token_micro": gorm.Expr("CASE WHEN balance_token_micro = 0 AND balance <> 0 THEN balance * ? + ? ELSE balance_token_micro + ? END", a.idrPerUSD, tokenCredits, tokenCredits),
		"balance": gorm.Expr("balance + ?", amount),
	})
	if res.Error != nil { return BillingEvent{}, false, res.Error }
	if res.RowsAffected == 0 { return BillingEvent{}, false, fmt.Errorf("tenant %d disappeared while crediting", tenantID) }
	return ev, true, nil
}

// creditEvent records a unique credit and adds its amount to the tenant in one
// transaction.
func (a *app) creditEvent(t *Tenant, externalRef, kind string, amount int64, extra BillingEvent) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	credited := false
	err := a.db.Transaction(func(tx *gorm.DB) error {
		_, fresh, err := a.creditEventTx(tx, t.ID, externalRef, kind, amount, extra)
		credited = fresh
		return err
	})
	return credited, err
}

// recordPendingProof stores a tenant-submitted payment notification for later
// operator approval. It never credits balance by itself: only the vendor admin
// key may do that directly.
func (a *app) recordPendingProof(t *Tenant, externalRef string, amount int64, extra BillingEvent) (bool, error) {
	if strings.TrimSpace(externalRef) == "" {
		return false, errors.New("missing billing idempotency key")
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	tokenCredits := extra.TokenCreditsMicro
	if tokenCredits <= 0 && amount > 0 { tokenCredits = amount * a.idrPerUSD }
	ev := BillingEvent{ExternalRef: externalRef, TenantID: t.ID, Kind: billingKindProof, AmountMicro: amount, TokenCreditsMicro: tokenCredits, Currency: extra.Currency, Status: billingStatusPending, InvoiceRef: extra.InvoiceRef, TransactionID: extra.TransactionID, ProofURL: extra.ProofURL, Note: extra.Note}
	if ev.Currency == "" { ev.Currency = "IDR" }
	res := a.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "external_ref"}},
		DoNothing: true,
	}).Create(&ev)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil // duplicate notification
	}
	return true, nil
}

// approveBillingEvent credits a pending proof exactly once. The conditional
// status update plus the shared mutex make concurrent approvals safe.
func (a *app) approveBillingEvent(id uint) (BillingEvent, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	var ev BillingEvent
	changed := false
	err := a.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&ev, id).Error; err != nil {
			return err
		}
		if ev.Status == billingStatusCredited {
			return nil
		}
		if ev.Status != billingStatusPending {
			return fmt.Errorf("billing event is %s, not pending", ev.Status)
		}
		if ev.AmountMicro <= 0 {
			return errors.New("billing event has no credit amount")
		}
		// A tenant can submit a pending proof for a payment that was later
		// credited through the trusted endpoint. Approving that stale row would
		// credit the same invoice twice, so refuse when another credited event
		// for this tenant shares the transaction or invoice reference.
		var credited BillingEvent
		dup := tx.Where("tenant_id = ? AND status = ? AND id <> ? AND "+
			"((? <> '' AND transaction_id = ?) OR (? <> '' AND invoice_ref = ?))",
			ev.TenantID, billingStatusCredited, ev.ID,
			ev.TransactionID, ev.TransactionID, ev.InvoiceRef, ev.InvoiceRef).
			First(&credited)
		if dup.Error == nil {
			return fmt.Errorf("%w by event %d", errAlreadyCredited, credited.ID)
		}
		if !errors.Is(dup.Error, gorm.ErrRecordNotFound) {
			return dup.Error
		}
		now := time.Now().UTC()
		res := tx.Model(&BillingEvent{}).
			Where("id = ? AND status = ?", ev.ID, billingStatusPending).
			Updates(map[string]any{"status": billingStatusCredited, "credited_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return tx.First(&ev, id).Error
		}
		credit := tx.Model(&Tenant{}).Where("id = ?", ev.TenantID).
			UpdateColumn("balance", gorm.Expr("balance + ?", ev.AmountMicro))
		if credit.Error != nil {
			return credit.Error
		}
		if credit.RowsAffected == 0 {
			return fmt.Errorf("tenant %d disappeared while approving credit", ev.TenantID)
		}
		ev.Status = billingStatusCredited
		ev.CreditedAt = &now
		changed = true
		return nil
	})
	return ev, changed, err
}

// meter charges the tenant for one call: computes cost from token counts and
// per-model pricing, decrements the balance and appends the ledger row. If the
// reservation was postpaid, the call may be recorded as postpaid overage debt
// (charge_status=postpaid, cost_micro=0, attempted_cost_micro=actual). A call
// that is not postpaid-authorized and cannot be debited is recorded as
// insufficient so it can be reconciled rather than silently looking free.
func (a *app) meter(t *Tenant, m *ModelConfig, kind string, in, out int64, reservationID uint64) {
	attemptedUSD := chargeMicro(m, in, out)
	attemptedCredits := a.tokenCreditsMicro(attemptedUSD)
	a.mu.Lock()
	resSource := "prepaid"
	if reservationID != 0 {
		if r, ok := a.reservations[reservationID]; ok { resSource = r.source }
		delete(a.reservations, reservationID)
	}
	res := a.db.Model(&Tenant{}).Where("id = ? AND (balance_token_micro >= ? OR (balance_token_micro = 0 AND balance * ? >= ?))", t.ID, attemptedCredits, a.idrPerUSD, attemptedCredits).
		Updates(map[string]any{"balance_token_micro": gorm.Expr("CASE WHEN balance_token_micro >= ? THEN balance_token_micro - ? WHEN balance_token_micro = 0 AND balance * ? >= ? THEN balance * ? - ? ELSE balance_token_micro END", attemptedCredits, attemptedCredits, a.idrPerUSD, attemptedCredits, a.idrPerUSD, attemptedCredits)})
	charged := res.Error == nil && res.RowsAffected > 0
	chargedUSD, chargedCredits := int64(0), int64(0)
	status, bucket := chargeStatusPaid, billingBucketPrepaid
	if charged {
		chargedUSD, chargedCredits = attemptedUSD, attemptedCredits
	} else if attemptedCredits > 0 {
		if resSource == chargeStatusPostpaid && a.billingMode(t) == billingModePostpaidOverage {
			status, bucket, chargedCredits = chargeStatusPostpaid, billingBucketOverage, attemptedCredits
		} else {
			status, bucket = chargeStatusInsufficient, billingBucketInsufficient
		}
	}
	a.db.Create(&UsageRecord{TenantID: t.ID, Model: m.ID, Kind: kind, InputTokens: in, OutputTokens: out, CostMicro: chargedUSD, AttemptedCostMicro: attemptedUSD, TokenCreditsMicro: chargedCredits, ChargeStatus: status, BillingBucket: bucket})
	a.mu.Unlock()
	if charged {
		log.Printf("[meter] tenant=%d model=%s kind=%s in=%d out=%d credits_micro=%d usd_micro=%d", t.ID, m.ID, kind, in, out, chargedCredits, chargedUSD)
	} else if status == chargeStatusPostpaid {
		log.Printf("[meter] tenant=%d postpaid overage model=%s credits_micro=%d", t.ID, m.ID, attemptedCredits)
	} else {
		log.Printf("[meter] tenant=%d insufficient token credits for cost=%d", t.ID, attemptedCredits)
	}
}

func (a *app) tenantBalance(t *Tenant) int64 {
	return a.tenantBalanceByID(t.ID)
}

func (a *app) tenantBalanceByID(id uint) int64 {
	var cur Tenant
	if err := a.db.First(&cur, id).Error; err != nil { return 0 }
	if cur.BalanceTokenMicro != 0 || cur.Balance == 0 { return cur.BalanceTokenMicro }
	return cur.Balance * a.idrPerUSD
}

func (a *app) tenantLegacyBalanceMicro(id uint) int64 {
	var cur Tenant
	if err := a.db.First(&cur, id).Error; err != nil { return 0 }
	return cur.Balance
}

// ---------------------------------------------------------------------------
// /v1/chat/completions
// ---------------------------------------------------------------------------

type chatRequest struct {
	Model      string          `json:"model"`
	Messages   []chatMessage   `json:"messages"`
	Stream     bool            `json:"stream"`
	Task       string          `json:"task"`
	Temp       json.RawMessage `json:"temperature"`
	Tools      json.RawMessage `json:"tools,omitempty"`
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    string          `json:"content,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// forwardToolChat handles tool-calling chat requests by passing tool schemas
// and tool-result messages through to the upstream provider. This keeps the
// gateway data-blind (it never executes tools) while still authenticating,
// reserving/metering tokens, and using the vendor's model/provider config.
// MVP: non-streaming only; supports openai-compatible and ollama providers.
func (a *app) forwardToolChat(w http.ResponseWriter, r *http.Request, t *Tenant, m *ModelConfig, in chatRequest) {
	if in.Stream {
		writeErr(w, http.StatusBadRequest, "streaming is not supported for tool-calling requests")
		return
	}
	if m.Provider != "openai" && m.Provider != "ollama" {
		writeErr(w, http.StatusBadRequest, "tool calling is currently supported for openai-compatible and ollama providers only")
		return
	}
	msgs := make([]map[string]any, 0, len(in.Messages)+1)
	// Tool calls are forwarded verbatim apart from the vendor prompt, so the
	// task template must still supply provider options. Without this the
	// request never sets num_ctx and Ollama falls back to its 4096-token
	// default, rejecting larger agent/RAG prompts outright.
	tpl := a.cfg.Prompts[in.Task]
	reserved := a.cfg.outputReserveTokens(tpl)
	// Preserve vendor task prompt (language/grounding rules) for tool-calling too.
	prompt := ""
	if in.Task != "" && in.Task != "editor_chat" {
		var perr error
		prompt, perr = composeSystemPrompt(tpl)
		if perr != nil {
			writeErr(w, http.StatusInternalServerError, perr.Error())
			return
		}
	}
	if prompt != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": prompt})
	}
	for _, m0 := range in.Messages {
		msg := map[string]any{"role": m0.Role}
		if m0.Content != "" || len(m0.ToolCalls) == 0 {
			msg["content"] = m0.Content
		}
		if len(m0.ToolCalls) > 0 {
			var tc any
			if err := json.Unmarshal(m0.ToolCalls, &tc); err == nil {
				msg["tool_calls"] = tc
			}
		}
		if m0.ToolCallID != "" {
			msg["tool_call_id"] = m0.ToolCallID
		}
		if m0.Name != "" {
			msg["name"] = m0.Name
		}
		msgs = append(msgs, msg)
	}
	body := map[string]any{"model": m.ID, "messages": msgs, "stream": false}
	if len(in.Tools) > 0 {
		var tools any
		if err := json.Unmarshal(in.Tools, &tools); err == nil {
			body["tools"] = tools
		}
	}
	if len(in.ToolChoice) > 0 {
		var tc any
		if err := json.Unmarshal(in.ToolChoice, &tc); err == nil {
			body["tool_choice"] = tc
		}
	}
	applyChatOptions(body, m.Provider, tpl, reserved, a.cfg.providerNumThreads(m.Provider))
	resID, err := a.reserveSpend(t, m, estimateProviderMsgTokensForRaw(msgs), reserved)
	if err != nil {
		writeErr(w, http.StatusPaymentRequired, err.Error())
		return
	}
	payload, _ := json.Marshal(body)
	baseURL := a.cfg.providerBaseURL(m.Provider)
	apiKey := a.cfg.providerAPIKey(m.Provider)

	var (
		outMsg      map[string]any
		finish      = "stop"
		tin, tout   int64
		status      int
		rawResp     []byte
		callErr     error
	)

	if m.Provider == "ollama" {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(baseURL, "/")+"/api/chat", bytes.NewReader(payload))
		if err != nil {
			a.releaseSpend(resID)
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			a.releaseSpend(resID)
			writeErr(w, http.StatusBadGateway, fmt.Errorf("ollama unreachable: %w", err).Error())
			return
		}
		defer resp.Body.Close()
		rawResp, _ = io.ReadAll(resp.Body)
		status = resp.StatusCode
		if status != http.StatusOK {
			a.releaseSpend(resID)
			writeErr(w, http.StatusBadGateway, fmt.Sprintf("ollama status %d: %s", status, strings.TrimSpace(string(rawResp))))
			return
		}
		var fr struct {
			Message struct {
				Role      string          `json:"role"`
				Content   string          `json:"content"`
				ToolCalls json.RawMessage `json:"tool_calls,omitempty"`
			} `json:"message"`
			PromptEvalCount int64 `json:"prompt_eval_count"`
			EvalCount       int64 `json:"eval_count"`
			DoneReason      string `json:"done_reason"`
		}
		if err := json.Unmarshal(rawResp, &fr); err != nil {
			a.releaseSpend(resID)
			writeErr(w, http.StatusBadGateway, "invalid ollama response")
			return
		}
		outMsg = map[string]any{"role": "assistant", "content": fr.Message.Content}
		if len(fr.Message.ToolCalls) > 0 {
			var tc any
			if err := json.Unmarshal(fr.Message.ToolCalls, &tc); err == nil {
				outMsg["tool_calls"] = tc
				finish = "tool_calls"
			}
		}
		tin, tout = fr.PromptEvalCount, fr.EvalCount
		_ = callErr
	} else {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(baseURL, "/")+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			a.releaseSpend(resID)
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			a.releaseSpend(resID)
			writeErr(w, http.StatusBadGateway, fmt.Errorf("provider unreachable: %w", err).Error())
			return
		}
		defer resp.Body.Close()
		rawResp, _ = io.ReadAll(resp.Body)
		status = resp.StatusCode
		if status != http.StatusOK {
			a.releaseSpend(resID)
			writeErr(w, http.StatusBadGateway, fmt.Sprintf("provider status %d: %s", status, strings.TrimSpace(string(rawResp))))
			return
		}
		var fr struct {
			Choices []struct {
				Message      json.RawMessage `json:"message"`
				FinishReason string          `json:"finish_reason"`
			} `json:"choices"`
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(rawResp, &fr); err != nil {
			a.releaseSpend(resID)
			writeErr(w, http.StatusBadGateway, "invalid provider response")
			return
		}
		outMsg = map[string]any{"role": "assistant", "content": ""}
		if len(fr.Choices) > 0 && len(fr.Choices[0].Message) > 0 {
			var mAny map[string]any
			if err := json.Unmarshal(fr.Choices[0].Message, &mAny); err == nil {
				outMsg = mAny
			}
			if fr.Choices[0].FinishReason != "" {
				finish = fr.Choices[0].FinishReason
			}
		}
		tin, tout = fr.Usage.PromptTokens, fr.Usage.CompletionTokens
	}

	a.meter(t, m, "chat", tin, tout, resID)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-gw",
		"object":  "chat.completion",
		"model":   m.ID,
		"created": time.Now().Unix(),
		"choices": []map[string]any{{"index": 0, "finish_reason": finish, "message": outMsg}},
		"usage": map[string]any{
			"prompt_tokens":     tin,
			"completion_tokens": tout,
			"total_tokens":      tin + tout,
		},
	})
}

// defaultToolNumCtx is the context window used for a tool-calling request whose
// task has no num_ctx. It matches the smallest explicit chat task so agent
// prompts are not silently truncated to Ollama's 4096-token default.
const defaultToolNumCtx = 8192

// applyChatOptions copies a task template's provider options onto a raw chat
// body. handleChat builds typed ChatOptions, but forwardToolChat constructs its
// own body (it forwards OpenAI tool schemas and tool-result messages verbatim),
// so it must apply the same options explicitly.
func applyChatOptions(body map[string]any, provider string, tpl PromptTemplate, reserved int64, numThread int) {
	if provider == "ollama" {
		options := map[string]any{}
		if tpl.Temperature != nil {
			options["temperature"] = *tpl.Temperature
		}
		if tpl.NumCtx > 0 {
			options["num_ctx"] = tpl.NumCtx
		} else {
			options["num_ctx"] = defaultToolNumCtx
		}
		if reserved > 0 {
			options["num_predict"] = int(reserved)
		}
		if numThread > 0 {
			options["num_thread"] = numThread
		}
		body["options"] = options
		if tpl.Format != "" {
			body["format"] = tpl.Format
		}
		return
	}
	if tpl.Temperature != nil {
		body["temperature"] = *tpl.Temperature
	}
	if reserved > 0 {
		body["max_tokens"] = int(reserved)
	}
	if tpl.Format == "json" {
		body["response_format"] = map[string]any{"type": "json_object"}
	}
}

func estimateProviderMsgTokensForRaw(msgs []map[string]any) int64 {
	var total int64
	for _, m := range msgs {
		if c, ok := m["content"].(string); ok {
			total += int64(len(c)/4 + 1)
		}
		b, _ := json.Marshal(m)
		total += int64(len(b) / 8)
	}
	if total < 1 {
		return 1
	}
	return total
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
	// Tool-calling requests (agent loop): pass through tool schemas/messages to
	// the provider. The gateway remains data-blind; DMS executes tools.
	if len(in.Tools) > 0 {
		a.forwardToolChat(w, r, t, m, in)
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
	if !(in.Task == "editor_chat" && editMode) {
		var err error
		prompt, err = composeSystemPrompt(tpl)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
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

	// Hold the worst-case cost before spending provider compute. Input is
	// estimated from the final, prompt-injected messages; output is capped to
	// the task's num_predict or the operator's global reserve, so a client
	// cannot avoid the reserve by changing the task field.
	reserved := a.cfg.outputReserveTokens(tpl)
	resID, err := a.reserveSpend(t, m, estimateProviderMsgTokens(msgs), reserved)
	if err != nil {
		writeErr(w, http.StatusPaymentRequired, err.Error())
		return
	}

	prov, ok := a.providerFor(m.Provider)
	if !ok {
		a.releaseSpend(resID)
		writeErr(w, http.StatusInternalServerError, "provider not configured: "+m.Provider)
		return
	}
	baseURL := a.cfg.providerBaseURL(m.Provider)
	apiKey := a.cfg.providerAPIKey(m.Provider)
	opts := ChatOptions{
		Temperature: tpl.Temperature,
		NumCtx:      tpl.NumCtx,
		NumPredict:  int(reserved),
		NumThread:   a.cfg.providerNumThreads(m.Provider),
		Format:      tpl.Format,
	}

	if !in.Stream {
		content, tin, tout, err := prov.Chat(r.Context(), baseURL, apiKey, m.ID, msgs, false, opts, nil)
		if err != nil {
			a.releaseSpend(resID)
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		a.meter(t, m, "chat", tin, tout, resID)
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
		a.releaseSpend(resID)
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
	a.meter(t, m, "chat", tin, tout, resID)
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
	estIn := estimateTokens(inputs...)
	if err := a.checkAllotment(t, estIn); err != nil {
		writeErr(w, http.StatusTooManyRequests, err.Error())
		return
	}
	resID, err := a.reserveSpend(t, m, estIn, 0)
	if err != nil {
		writeErr(w, http.StatusPaymentRequired, err.Error())
		return
	}
	prov, ok := a.providerFor(m.Provider)
	if !ok {
		a.releaseSpend(resID)
		writeErr(w, http.StatusInternalServerError, "provider not configured: "+m.Provider)
		return
	}
	vecs, tin, err := prov.Embed(r.Context(), a.cfg.providerBaseURL(m.Provider), a.cfg.providerAPIKey(m.Provider), m.ID, inputs)
	if err != nil {
		a.releaseSpend(resID)
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if tin == 0 {
		tin = estimateTokens(inputs...)
	}
	a.meter(t, m, "embed", tin, 0, resID)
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
	inToks, outToks, cost, attempted, unpaid := a.monthBillingUsage(t)
	s := a.subscriptionFor(t)
	var sub *map[string]any
	if s != nil {
		sub = &map[string]any{
			"name": s.Name,
			"monthly_input_tokens": s.MonthlyInputTokens,
			"monthly_output_tokens": s.MonthlyOutputTokens,
			"billing_mode": s.BillingMode,
			"currency": s.Currency,
			"monthly_price_micro": s.MonthlyPriceMicro,
			"included_token_credits": s.IncludedTokenCredits,
			"token_pack_price_micro": s.TokenPackPriceMicro,
			"token_pack_credits": s.TokenPackCredits,
			"overage_price_micro_per_credit": s.OveragePriceMicroPerCredit,
						"overage_credit_limit_micro": s.OverageCreditLimitMicro,
			"overage_credit_limit_token_micro": s.OverageCreditLimitTokenMicro,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": t.Name,
		"balance_micro": a.tenantLegacyBalanceMicro(t.ID),
		"balance_token_micro": a.tenantBalance(t),
		"subscription": sub,
		"billing_mode": a.billingMode(t),
		"currency": "IDR",
		"idr_per_usd": a.idrPerUSD,
		"unbilled_postpaid_micro": a.unbilledPostpaidMicro(t),
		"unbilled_postpaid_token_micro": a.unbilledPostpaidTokenMicro(t),
		"overage_credit_limit_micro": a.overageCreditLimit(t),
		"overage_credit_limit_token_micro": a.overageCreditLimitTokenMicro(t),
		"usage_this_month": map[string]any{"input_tokens": inToks, "output_tokens": outToks, "cost_micro": cost, "attempted_cost_micro": attempted, "unpaid_calls": unpaid},
	})
}

// handleTokenPurchase is vendor-side token credit replenishment (guarded by the
// admin key sent as X-API-Key; the superadmin console calls this).
func (a *app) handleTokenPurchase(w http.ResponseWriter, r *http.Request) {
	if !a.adminOK(r) { writeErr(w, http.StatusUnauthorized, "invalid admin key"); return }
	var in struct { Key string `json:"key"`; AmountMicro int64 `json:"amount_micro"`; TokenCredits int64 `json:"token_credits"`; IdempotencyKey string `json:"idempotency_key"` }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil { writeErr(w, http.StatusBadRequest, "invalid body"); return }
	tokenCreditsMicro := in.TokenCredits * 1_000_000
	if tokenCreditsMicro <= 0 && in.AmountMicro > 0 { tokenCreditsMicro = in.AmountMicro * a.idrPerUSD }
	if tokenCreditsMicro <= 0 { writeErr(w, http.StatusBadRequest, "token_credits or amount_micro must be positive"); return }
	var t Tenant
	if err := a.db.Where("key = ?", in.Key).First(&t).Error; err != nil { writeErr(w, http.StatusNotFound, "tenant not found"); return }
	if key := strings.TrimSpace(in.IdempotencyKey); key != "" {
		ref := fmt.Sprintf("token_purchase:%d:%s", t.ID, key)
		credited, err := a.creditEvent(&t, ref, billingKindTokenPurchase, in.AmountMicro, BillingEvent{TokenCreditsMicro: tokenCreditsMicro, Currency: "IDR", Note: "legacy key token purchase"})
		if err != nil { log.Printf("[token-purchase] credit failed: tenant=%d err=%v", t.ID, err); writeErr(w, http.StatusInternalServerError, "could not credit token purchase"); return }
		writeJSON(w, http.StatusOK, map[string]any{"balance_micro": a.tenantBalance(&t), "balance_token_micro": a.tenantBalance(&t), "duplicate": !credited}); return
	}
	a.addBalance(&t, in.AmountMicro, tokenCreditsMicro)
	writeJSON(w, http.StatusOK, map[string]any{"balance_micro": a.tenantBalance(&t), "balance_token_micro": a.tenantBalance(&t)})
}

func (a *app) addBalance(t *Tenant, amountMicro, tokenCreditsMicro int64) {
	a.mu.Lock(); defer a.mu.Unlock()
	if tokenCreditsMicro <= 0 && amountMicro > 0 { tokenCreditsMicro = amountMicro * a.idrPerUSD }
	a.db.Model(&Tenant{}).Where("id = ?", t.ID).Updates(map[string]any{
		"balance": gorm.Expr("balance + ?", amountMicro),
		"balance_token_micro": gorm.Expr("CASE WHEN balance_token_micro = 0 AND balance <> 0 THEN balance * ? + ? ELSE balance_token_micro + ? END", a.idrPerUSD, tokenCreditsMicro, tokenCreditsMicro),
	})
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
func normalizeBillingMode(mode string) (string, error) {
	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "" {
		return billingModePrepaid, nil
	}
	switch mode {
	case billingModePrepaid, billingModePostpaidOverage:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid billing_mode: %s", mode)
	}
}

func (a *app) handleCreateSubscription(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var in struct {
		Name                    string `json:"name"`
		MonthlyInputTokens      int64  `json:"monthly_input_tokens"`
		MonthlyOutputTokens     int64  `json:"monthly_output_tokens"`
		BillingMode             string `json:"billing_mode"`
		MonthlyFeeMicro         int64  `json:"monthly_fee_micro"`
		OverageCreditLimitMicro int64  `json:"overage_credit_limit_micro"`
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
		writeErr(w, http.StatusBadRequest, "token allotments cannot be negative")
		return
	}
	if in.MonthlyFeeMicro < 0 || in.OverageCreditLimitMicro < 0 {
		writeErr(w, http.StatusBadRequest, "billing amounts cannot be negative")
		return
	}
	mode, err := normalizeBillingMode(in.BillingMode)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if mode == billingModePostpaidOverage && in.OverageCreditLimitMicro <= 0 {
		writeErr(w, http.StatusBadRequest, "postpaid_overage subscriptions require overage_credit_limit_micro > 0")
		return
	}
	s := Subscription{
		Name:                    strings.TrimSpace(in.Name),
		MonthlyInputTokens:      in.MonthlyInputTokens,
		MonthlyOutputTokens:     in.MonthlyOutputTokens,
		BillingMode:             mode,
		MonthlyFeeMicro:         in.MonthlyFeeMicro,
		OverageCreditLimitMicro: in.OverageCreditLimitMicro,
	}
	if err := a.db.Create(&s).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not create subscription")
		return
	}
	writeJSON(w, http.StatusCreated, s)
}

// handleUpdateSubscription patches a subscription class.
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
		Name *string `json:"name"`
		MonthlyInputTokens *int64 `json:"monthly_input_tokens"`
		MonthlyOutputTokens *int64 `json:"monthly_output_tokens"`
		BillingMode *string `json:"billing_mode"`
		Currency *string `json:"currency"`
		MonthlyPriceMicro *int64 `json:"monthly_price_micro"`
		IncludedTokenCredits *int64 `json:"included_token_credits"`
		TokenPackPriceMicro *int64 `json:"token_pack_price_micro"`
		TokenPackCredits *int64 `json:"token_pack_credits"`
		OveragePriceMicroPerCredit *int64 `json:"overage_price_micro_per_credit"`
		TokenPriceMicroPerMillion *int64 `json:"token_price_micro_per_million"`
		MonthlyFeeMicro *int64 `json:"monthly_fee_micro"`
		OverageCreditLimitMicro *int64 `json:"overage_credit_limit_micro"`
		OverageCreditLimitTokenMicro *int64 `json:"overage_credit_limit_token_micro"`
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
			writeErr(w, http.StatusBadRequest, "token allotment cannot be negative")
			return
		}
		updates["monthly_input_tokens"] = *in.MonthlyInputTokens
	}
	if in.MonthlyOutputTokens != nil {
		if *in.MonthlyOutputTokens < 0 {
			writeErr(w, http.StatusBadRequest, "token allotment cannot be negative")
			return
		}
		updates["monthly_output_tokens"] = *in.MonthlyOutputTokens
	}
	if in.MonthlyFeeMicro != nil {
		if *in.MonthlyFeeMicro < 0 { writeErr(w, http.StatusBadRequest, "monthly_fee_micro cannot be negative"); return }
		updates["monthly_fee_micro"] = *in.MonthlyFeeMicro
	}
	if in.Currency != nil {
		cur := strings.TrimSpace(strings.ToUpper(*in.Currency))
		if cur == "" { cur = "IDR" }
		updates["currency"] = cur
	}
	if in.MonthlyPriceMicro != nil {
		if *in.MonthlyPriceMicro < 0 { writeErr(w, http.StatusBadRequest, "monthly_price_micro cannot be negative"); return }
		updates["monthly_price_micro"] = *in.MonthlyPriceMicro
	}
	if in.IncludedTokenCredits != nil {
		if *in.IncludedTokenCredits < 0 { writeErr(w, http.StatusBadRequest, "included_token_credits cannot be negative"); return }
		updates["included_token_credits"] = *in.IncludedTokenCredits
	}
	if in.TokenPackPriceMicro != nil {
		if *in.TokenPackPriceMicro < 0 { writeErr(w, http.StatusBadRequest, "token_pack_price_micro cannot be negative"); return }
		updates["token_pack_price_micro"] = *in.TokenPackPriceMicro
	}
	if in.TokenPackCredits != nil {
		if *in.TokenPackCredits < 0 { writeErr(w, http.StatusBadRequest, "token_pack_credits cannot be negative"); return }
		updates["token_pack_credits"] = *in.TokenPackCredits
	}
	if in.OveragePriceMicroPerCredit != nil {
		if *in.OveragePriceMicroPerCredit < 0 { writeErr(w, http.StatusBadRequest, "overage_price_micro_per_credit cannot be negative"); return }
		updates["overage_price_micro_per_credit"] = *in.OveragePriceMicroPerCredit
	}
	if in.TokenPriceMicroPerMillion != nil {
		if *in.TokenPriceMicroPerMillion < 0 { writeErr(w, http.StatusBadRequest, "token_price_micro_per_million cannot be negative"); return }
		updates["token_price_micro_per_million"] = *in.TokenPriceMicroPerMillion
	}
	if in.OverageCreditLimitMicro != nil { if *in.OverageCreditLimitMicro < 0 { writeErr(w, http.StatusBadRequest, "overage_credit_limit_micro cannot be negative"); return }; updates["overage_credit_limit_micro"] = *in.OverageCreditLimitMicro }
	if in.OverageCreditLimitTokenMicro != nil { if *in.OverageCreditLimitTokenMicro < 0 { writeErr(w, http.StatusBadRequest, "overage_credit_limit_token_micro cannot be negative"); return }; updates["overage_credit_limit_token_micro"] = *in.OverageCreditLimitTokenMicro }
	mode := s.BillingMode
	if in.BillingMode != nil {
		m, err := normalizeBillingMode(*in.BillingMode)
		if err != nil { writeErr(w, http.StatusBadRequest, err.Error()); return }
		mode = m
		updates["billing_mode"] = m
	}
	limit := s.OverageCreditLimitMicro
	if in.OverageCreditLimitMicro != nil { limit = *in.OverageCreditLimitMicro }
	limitToken := s.OverageCreditLimitTokenMicro
	if in.OverageCreditLimitTokenMicro != nil { limitToken = *in.OverageCreditLimitTokenMicro }
	if mode == billingModePostpaidOverage && limit <= 0 && limitToken <= 0 {
		writeErr(w, http.StatusBadRequest, "postpaid_overage subscriptions require an overage credit limit > 0")
		return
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
	ID                      uint          `json:"id"`
	Name                    string        `json:"name"`
	Key                     string        `json:"key,omitempty"`
	BalanceMicro            int64         `json:"balance_micro"`
	BalanceTokenMicro       int64         `json:"balance_token_micro"`
	Enabled                 bool          `json:"enabled"`
	Subscription            *Subscription `json:"subscription,omitempty"`
	AllowedOrigins          []string      `json:"allowed_origins"`
	BillingMode             string        `json:"billing_mode"`
	Currency                string        `json:"currency"`
	OverageCreditLimitMicro *int64        `json:"overage_credit_limit_micro,omitempty"`
	OverageCreditLimitTokenMicro *int64   `json:"overage_credit_limit_token_micro,omitempty"`
	UnbilledPostpaidMicro   int64         `json:"unbilled_postpaid_micro"`
	UnbilledPostpaidTokenMicro int64      `json:"unbilled_postpaid_token_micro"`
	UsageThisMonth          struct {
		InputTokens        int64 `json:"input_tokens"`
		OutputTokens       int64 `json:"output_tokens"`
		CostMicro          int64 `json:"cost_micro"`
		AttemptedCostMicro int64 `json:"attempted_cost_micro"`
		UnpaidCalls        int64 `json:"unpaid_calls"`
	} `json:"usage_this_month"`
	CreatedAt time.Time `json:"created_at"`
}

func (a *app) tenantAdminViewOf(t Tenant) tenantAdminView {
	v := tenantAdminView{
		ID:                      t.ID,
		Name:                    t.Name,
		BalanceMicro:            a.tenantLegacyBalanceMicro(t.ID),
		BalanceTokenMicro:       a.tenantBalance(&t),
		Enabled:                 t.Enabled,
		AllowedOrigins:          t.AllowedOrigins,
		BillingMode:             a.billingMode(&t),
		Currency:                "IDR",
		OverageCreditLimitMicro: t.OverageCreditLimitMicro,
		OverageCreditLimitTokenMicro: t.OverageCreditLimitTokenMicro,
		UnbilledPostpaidMicro:   a.unbilledPostpaidMicro(&t),
		UnbilledPostpaidTokenMicro: a.unbilledPostpaidTokenMicro(&t),
		CreatedAt:               t.CreatedAt,
	}
	v.Subscription = a.subscriptionFor(&t)
	in, out, cost, attempted, unpaid := a.monthBillingUsage(&t)
	v.UsageThisMonth.InputTokens = in
	v.UsageThisMonth.OutputTokens = out
	v.UsageThisMonth.CostMicro = cost
	v.UsageThisMonth.AttemptedCostMicro = attempted
	v.UsageThisMonth.UnpaidCalls = unpaid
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

// handleTenantTokenPurchase adds prepaid token credit to a tenant by id.
func (a *app) handleTenantTokenPurchase(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	var in struct {
		AmountMicro    int64  `json:"amount_micro"`
		TokenCredits   int64  `json:"token_credits"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil { writeErr(w, http.StatusBadRequest, "invalid body"); return }
	tokenCreditsMicro := in.TokenCredits * 1_000_000
	if tokenCreditsMicro <= 0 && in.AmountMicro > 0 { tokenCreditsMicro = in.AmountMicro * a.idrPerUSD }
	if tokenCreditsMicro <= 0 { writeErr(w, http.StatusBadRequest, "token_credits or amount_micro must be positive"); return }
	var t Tenant
	if err := a.db.First(&t, id).Error; err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	if key := strings.TrimSpace(in.IdempotencyKey); key != "" {
		ref := fmt.Sprintf("token_purchase:%d:%s", t.ID, key)
		credited, err := a.creditEvent(&t, ref, billingKindTokenPurchase, in.AmountMicro, BillingEvent{TokenCreditsMicro: tokenCreditsMicro, Currency: "IDR", Note: "operator token purchase"})
		if err != nil { log.Printf("[token-purchase] credit failed: tenant=%d err=%v", t.ID, err); writeErr(w, http.StatusInternalServerError, "could not credit token purchase"); return }
		writeJSON(w, http.StatusOK, map[string]any{"balance_micro": a.tenantBalance(&t), "balance_token_micro": a.tenantBalance(&t), "duplicate": !credited})
		return
	}
	a.addBalance(&t, in.AmountMicro, tokenCreditsMicro)
	writeJSON(w, http.StatusOK, map[string]any{"balance_micro": a.tenantBalance(&t), "balance_token_micro": a.tenantBalance(&t)})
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
		Model              string
		InputTokens        int64
		OutputTokens       int64
		CostMicro          int64
		AttemptedCostMicro int64
		UnpaidCalls        int64
		CallCount          int64
	}
	var rows []row
	a.db.Model(&UsageRecord{}).
		Select("model, COALESCE(SUM(input_tokens),0) as input_tokens, "+
			"COALESCE(SUM(output_tokens),0) as output_tokens, COALESCE(SUM(cost_micro),0) as cost_micro, "+
			"COALESCE(SUM(attempted_cost_micro),0) as attempted_cost_micro, "+
			"COALESCE(SUM(CASE WHEN charge_status <> 'paid' THEN 1 ELSE 0 END),0) as unpaid_calls, "+
			"COUNT(*) as call_count").
		Where("tenant_id = ? AND created_at >= ?", id, monthStart).
		Group("model").
		Order("cost_micro DESC").
		Scan(&rows)

	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, map[string]any{
			"model":                row.Model,
			"input_tokens":         row.InputTokens,
			"output_tokens":        row.OutputTokens,
			"cost_micro":           row.CostMicro,
			"attempted_cost_micro": row.AttemptedCostMicro,
			"unpaid_calls":         row.UnpaidCalls,
			"call_count":           row.CallCount,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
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
		"effective_origin": a.effectiveOriginFor(),
	})
}

// effectiveOriginFor reports the browser origins currently allowed by the
// gateway: the union of allow-lists of all enabled tenants. Same-origin
// requests are always allowed and are not listed.
func (a *app) effectiveOriginFor() []string {
	return a.activeTenantOrigins()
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

// handlePutTenantCORS replaces a tenant's browser origin allow-list. Pass
// {"origins": [...]}. An empty list contributes no origins; any other enabled
// tenants still do. Changes take effect on the next request with no restart.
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
		"effective_origin": a.effectiveOriginFor(),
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
	// Diagram analysis is opt-in from the DMS upload/re-index path. Keep the
	// header opaque here so the sidecar owns the figure extraction policy.
	if analyze := r.Header.Get("X-Analyze-Diagrams"); analyze != "" {
		proxyReq.Header.Set("X-Analyze-Diagrams", analyze)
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
	mux.HandleFunc("POST /api/admin/payment-proof", a.handleAdminPaymentProof)
	mux.HandleFunc("POST /v1/chat/completions", a.handleChat)
	mux.HandleFunc("POST /v1/embeddings", a.handleEmbed)
	mux.HandleFunc("GET /v1/models", a.handleModels)
	mux.HandleFunc("POST /v1/convert", a.handleConvert)
	mux.HandleFunc("GET /api/tenant", a.handleTenant)
	// Admin API — superadmin console backend (GATEWAY_ADMIN_KEY).
	mux.HandleFunc("POST /api/admin/topup", a.handleTokenPurchase)
	mux.HandleFunc("POST /api/admin/token-purchases", a.handleTokenPurchase)
	mux.HandleFunc("GET /api/admin/subscriptions", a.handleListSubscriptions)
	mux.HandleFunc("GET /api/subscriptions", a.handleListSubscriptions)
	mux.HandleFunc("POST /api/admin/subscriptions", a.handleCreateSubscription)
	mux.HandleFunc("PUT /api/admin/subscriptions/{id}", a.handleUpdateSubscription)
	mux.HandleFunc("DELETE /api/admin/subscriptions/{id}", a.handleDeleteSubscription)
	mux.HandleFunc("GET /api/admin/tenants", a.handleListTenants)
	mux.HandleFunc("POST /api/admin/tenants", a.handleCreateTenant)
	mux.HandleFunc("GET /api/admin/tenants/{id}", a.handleGetTenant)
	mux.HandleFunc("PUT /api/admin/tenants/{id}", a.handleUpdateTenant)
	mux.HandleFunc("POST /api/admin/tenants/{id}/topup", a.handleTenantTokenPurchase)
	mux.HandleFunc("POST /api/admin/tenants/{id}/token-purchases", a.handleTenantTokenPurchase)
	mux.HandleFunc("POST /api/admin/tenants/{id}/regenerate-key", a.handleTenantRegenerateKey)
	mux.HandleFunc("GET /api/admin/tenants/{id}/key", a.handleGetTenantKey)
	mux.HandleFunc("GET /api/admin/invoices", a.handleInvoices)
	mux.HandleFunc("POST /api/admin/invoices", a.handleCreateInvoice)
	mux.HandleFunc("POST /api/admin/invoices/generate-overage", a.handleGenerateOverageInvoices)
	mux.HandleFunc("GET /api/admin/invoices/{ref}", a.handleGetInvoice)
	mux.HandleFunc("POST /api/admin/invoices/{ref}/send", a.handleSendInvoice)
	mux.HandleFunc("POST /api/admin/invoices/{ref}/void", a.handleVoidInvoice)
	mux.HandleFunc("POST /api/admin/invoices/{ref}/mark-paid", a.handleMarkInvoicePaid)
	mux.HandleFunc("GET /v1/invoice/{ref}", a.handleInvoiceByRef)
	mux.HandleFunc("GET /api/admin/billing-events", a.handleListBillingEvents)
	mux.HandleFunc("POST /api/admin/billing-events/{id}/approve", a.handleApproveBillingEvent)
	mux.HandleFunc("GET /api/admin/tenants/{id}/usage-by-model", a.handleTenantModelUsage)
	mux.HandleFunc("POST /api/admin/tenants/{id}/webhooks", a.handleRegisterWebhook)
	mux.HandleFunc("GET /api/admin/tenants/{id}/webhooks", a.handleListTenantWebhooks)
	mux.HandleFunc("GET /api/admin/tenants/{id}/alerts", a.handleTenantAlertHistory)
	mux.HandleFunc("GET /api/admin/tenants/{id}/cors-origins", a.handleGetTenantCORS)
	mux.HandleFunc("PUT /api/admin/tenants/{id}/cors-origins", a.handlePutTenantCORS)
	mux.HandleFunc("DELETE /api/admin/webhooks/{id}", a.handleDeleteWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// Superadmin console (embedded Vue SPA dist) and legacy static doc.
	mux.HandleFunc("GET /billing-docs.html", serveConsole)
	mux.HandleFunc("GET /assets/", serveConsole)
	mux.HandleFunc("GET /{$}", serveConsole)
	mux.HandleFunc("GET /console", serveConsole)
	mux.HandleFunc("GET /console/", serveConsole)
	// SPA fallback for any non-API console path.
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") || r.URL.Path == "/healthz" {
			http.NotFound(w, r)
			return
		}
		serveConsole(w, r)
	})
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

// handleTenantStatus accepts tenant-submitted payment notifications. It NEVER
// credits balance: only the admin-key /api/admin/payment-proof endpoint or an
// explicit event approval may do that. Trust is derived from the X-API-Key
// header, not from body fields.
func (a *app) handleTenantStatus(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Status         string `json:"status"`
		Note           string `json:"note"`
		InvoiceRef     string `json:"invoice_ref"`
		Transaction    string `json:"transaction_id"`
		AmountMicro    int64  `json:"amount_micro"`
		TokenCredits   int64  `json:"token_credits"`
		ProofURL       string `json:"proof_url"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body")
		return
	}

	// Notifications without a credit amount are just acks (the old behaviour);
	// they need no idempotency record.
	if req.AmountMicro <= 0 && req.TokenCredits <= 0 {
		log.Printf("[tenant-status] %s: ack status=%s invoice_ref=%s tx=%s note=%q",
			r.RemoteAddr, req.Status, req.InvoiceRef, req.Transaction, req.Note)
		writeJSON(w, http.StatusOK, map[string]any{"ack": "received", "invoice_ref": req.InvoiceRef, "status": "ignored"})
		return
	}
	if req.AmountMicro <= 0 && req.TokenCredits > 0 { req.AmountMicro = req.TokenCredits * 1_000_000 / a.idrPerUSD }
	if req.AmountMicro <= 0 { req.AmountMicro = 1 } // minimal marker; token credits carried in extra

	t, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	base := billingRefBase(req.IdempotencyKey, req.Transaction, req.InvoiceRef)
	if base == "" {
		writeErr(w, http.StatusBadRequest, "invoice_ref, transaction_id or idempotency_key is required")
		return
	}
	// Pending tenant proofs live in their own namespace so a tenant cannot
	// pre-claim the key a trusted payment notification will later use.
	ref := fmt.Sprintf("pending:%d:%s", t.ID, base)
	tokenCreditsMicro := req.TokenCredits * 1_000_000
	if tokenCreditsMicro <= 0 && req.AmountMicro > 0 { tokenCreditsMicro = req.AmountMicro * a.idrPerUSD }
	extra := BillingEvent{InvoiceRef: req.InvoiceRef, TransactionID: req.Transaction, ProofURL: req.ProofURL, Note: req.Note, TokenCreditsMicro: tokenCreditsMicro, Currency: "IDR"}
	recorded, err := a.recordPendingProof(t, ref, req.AmountMicro, extra)
	if err != nil {
		log.Printf("[tenant-status] record proof failed: tenant=%d err=%v", t.ID, err)
		writeErr(w, http.StatusInternalServerError, "could not record payment proof")
		return
	}
	status := billingStatusPending
	if !recorded {
		status = "duplicate"
	}
	log.Printf("[tenant-status] tenant=%d %s: payment_status=%s status=%s invoice_ref=%s tx=%s amount_micro=%d proof=%s note=%q",
		t.ID, r.RemoteAddr, status, req.Status, req.InvoiceRef, req.Transaction,
		req.AmountMicro, req.ProofURL, req.Note)
	writeJSON(w, http.StatusOK, map[string]any{
		"ack": "received", "invoice_ref": req.InvoiceRef, "status": status,
	})
}

// handleAdminPaymentProof is the trusted counterpart to /v1/tenant-status:
// only GATEWAY_ADMIN_KEY may call it, and it credits immediately. Keeping this
// separate avoids forwarding a tenant-controlled body to an endpoint that can
// credit, and keeps trusted refs in a different namespace from pending proofs.
func (a *app) handleAdminPaymentProof(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var req struct {
		TenantKey string `json:"tenant_key"`; TenantID uint `json:"tenant_id"`; InvoiceRef string `json:"invoice_ref"`; Transaction string `json:"transaction_id"`; AmountMicro int64 `json:"amount_micro"`; TokenCredits int64 `json:"token_credits"`; ProofURL string `json:"proof_url"`; Note string `json:"note"`; IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil { writeErr(w, http.StatusBadRequest, "bad body"); return }
	tokenCreditsMicro := req.TokenCredits * 1_000_000
	if tokenCreditsMicro <= 0 && req.AmountMicro > 0 { tokenCreditsMicro = req.AmountMicro * a.idrPerUSD }
	if req.AmountMicro <= 0 && tokenCreditsMicro > 0 { req.AmountMicro = req.TokenCredits * 1_000_000 / a.idrPerUSD }
	if req.AmountMicro <= 0 && tokenCreditsMicro <= 0 { writeErr(w, http.StatusBadRequest, "amount_micro or token_credits must be positive"); return }
	var t *Tenant
	var err error
	switch {
	case strings.TrimSpace(req.TenantKey) != "":
		t = &Tenant{}
		err = a.db.Where("key = ?", strings.TrimSpace(req.TenantKey)).First(t).Error
	case req.TenantID != 0:
		t = &Tenant{}
		err = a.db.First(t, req.TenantID).Error
	default:
		writeErr(w, http.StatusBadRequest, "tenant_key or tenant_id is required")
		return
	}
	if err != nil {
		writeErr(w, http.StatusNotFound, "tenant not found")
		return
	}
	base := billingRefBase(req.IdempotencyKey, req.Transaction, req.InvoiceRef)
	if base == "" {
		writeErr(w, http.StatusBadRequest, "invoice_ref, transaction_id or idempotency_key is required")
		return
	}
	ref := fmt.Sprintf("credit:%d:%s", t.ID, base)
	extra := BillingEvent{InvoiceRef: req.InvoiceRef, TransactionID: req.Transaction, ProofURL: req.ProofURL, Note: req.Note, TokenCreditsMicro: tokenCreditsMicro, Currency: "IDR"}
	credited, err := a.creditEvent(t, ref, billingKindProof, req.AmountMicro, extra)
	if err != nil {
		log.Printf("[payment-proof] credit failed: tenant=%d err=%v", t.ID, err)
		writeErr(w, http.StatusInternalServerError, "could not credit payment proof")
		return
	}
	status := billingStatusCredited
	if !credited {
		status = "duplicate"
	}
	log.Printf("[payment-proof] tenant=%d %s: payment_status=%s invoice_ref=%s tx=%s amount_micro=%d",
		t.ID, r.RemoteAddr, status, req.InvoiceRef, req.Transaction, req.AmountMicro)
	writeJSON(w, http.StatusOK, map[string]any{
		"ack": "received", "invoice_ref": req.InvoiceRef, "status": status,
		"balance_micro": a.tenantBalance(t),
	})
}

// billingRefBase picks the stable caller-supplied idempotency key.
func billingRefBase(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(k); v != "" {
			return v
		}
	}
	return ""
}

// handleListBillingEvents lets the operator see tenant-submitted proofs and
// idempotent token purchases awaiting approval or already credited.
func (a *app) handleListBillingEvents(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var events []BillingEvent
	if err := a.db.Order("created_at desc").Limit(200).Find(&events).Error; err != nil {
		log.Printf("[billing-events] list failed: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not list billing events")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": events})
}

// handleApproveBillingEvent credits a pending tenant-submitted proof once.
func (a *app) handleApproveBillingEvent(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id == 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	ev, changed, err := a.approveBillingEvent(uint(id))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeErr(w, http.StatusNotFound, "billing event not found")
			return
		}
		if errors.Is(err, errAlreadyCredited) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		log.Printf("[billing-events] approve failed: id=%d err=%v", id, err)
		writeErr(w, http.StatusInternalServerError, "could not approve billing event")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"event":         ev,
		"changed":       changed,
		"balance_micro": a.tenantBalanceByID(ev.TenantID),
	})
}

// ---------------------------------------------------------------------------
// Manual invoices (vendor-issued)
// ---------------------------------------------------------------------------

var (
	errTenantRefRequired = errors.New("tenant_key or tenant_id is required")
	errInvoiceNotPayable = errors.New("invoice is not payable in its current status")
)

type invoiceLineInput struct {
	Description     string `json:"description"`
	Quantity        int64  `json:"quantity"`
	UnitAmountMicro int64  `json:"unit_amount_micro"`
}

// validInvoiceDate accepts the simple YYYY-MM-DD form used on printed invoices.
func validInvoiceDate(s string) bool {
	if s == "" {
		return true
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// normalizeInvoiceLines validates optional line items and returns their total.
// A line's amount is stored so later description edits cannot change history.
func normalizeInvoiceLines(inputs []invoiceLineInput) ([]InvoiceLine, int64, error) {
	if len(inputs) > 100 {
		return nil, 0, errors.New("too many invoice lines (max 100)")
	}
	lines := make([]InvoiceLine, 0, len(inputs))
	var total int64
	for i, in := range inputs {
		desc := strings.TrimSpace(in.Description)
		if desc == "" {
			return nil, 0, fmt.Errorf("line %d: description is required", i+1)
		}
		if len(desc) > 200 {
			return nil, 0, fmt.Errorf("line %d: description is too long", i+1)
		}
		qty := in.Quantity
		if qty <= 0 {
			return nil, 0, fmt.Errorf("line %d: quantity must be positive", i+1)
		}
		if in.UnitAmountMicro <= 0 {
			return nil, 0, fmt.Errorf("line %d: unit_amount_micro must be positive", i+1)
		}
		if in.UnitAmountMicro > (1<<63-1)/qty || total > (1<<63-1)-qty*in.UnitAmountMicro {
			return nil, 0, fmt.Errorf("line %d: amount overflow", i+1)
		}
		amount := qty * in.UnitAmountMicro
		total += amount
		lines = append(lines, InvoiceLine{
			Description:     desc,
			Quantity:        qty,
			UnitAmountMicro: in.UnitAmountMicro,
			AmountMicro:     amount,
		})
	}
	return lines, total, nil
}

// normalizeInvoiceCurrency accepts the two currencies the gateway supports.
// IDR is the default for vendor-issued invoices; USD remains available for
// operators who settle directly in the ledger's own unit.
func normalizeInvoiceCurrency(raw string) (string, error) {
	cur := strings.ToUpper(strings.TrimSpace(raw))
	if cur == "" {
		return invoiceCurrencyIDR, nil
	}
	if cur != invoiceCurrencyIDR && cur != invoiceCurrencyUSD {
		return "", errors.New("currency must be IDR or USD")
	}
	return cur, nil
}

// invoiceCreditAmount converts an invoice's own micro-unit into the gateway's
// micro-USD ledger unit. The rate is frozen on the invoice at creation so a
// later config change cannot alter what an already-issued invoice credits.
func invoiceCreditAmount(amount int64, currency string, rate int64) (credit, effectiveRate int64, err error) {
	if amount <= 0 {
		return 0, 0, errors.New("amount_micro must be positive")
	}
	switch currency {
	case invoiceCurrencyUSD:
		return amount, 1, nil
	case invoiceCurrencyIDR:
		if rate <= 0 {
			return 0, 0, errors.New("IDR exchange rate must be positive")
		}
		half := rate / 2
		if amount > (1<<63-1)-half {
			return 0, 0, errors.New("amount too large to convert")
		}
		credit = (amount + half) / rate // round to nearest micro-USD
		if credit <= 0 {
			return 0, 0, errors.New("amount is too small to convert to micro-USD")
		}
		return credit, rate, nil
	default:
		return 0, 0, errors.New("currency must be IDR or USD")
	}
}

func invoiceAuditNote(note string, inv Invoice) string {
	if inv.Currency != invoiceCurrencyIDR {
		return note
	}
	detail := fmt.Sprintf("converted from %d micro-IDR at %d IDR/USD", inv.AmountMicro, inv.ExchangeRate)
	if note == "" {
		return detail
	}
	return note + "; " + detail
}

func (a *app) tenantFromRefs(id uint, key string) (*Tenant, error) {
	switch {
	case strings.TrimSpace(key) != "":
		t := &Tenant{}
		err := a.db.Where("key = ?", strings.TrimSpace(key)).First(t).Error
		return t, err
	case id != 0:
		t := &Tenant{}
		err := a.db.First(t, id).Error
		return t, err
	default:
		return nil, errTenantRefRequired
	}
}

func (a *app) tenantNameByID(id uint) string {
	var t Tenant
	if err := a.db.Select("name").First(&t, id).Error; err != nil {
		return ""
	}
	return t.Name
}

func (a *app) loadInvoiceByRef(ref string) (Invoice, error) {
	var inv Invoice
	err := a.db.Where("ref = ?", strings.TrimSpace(ref)).First(&inv).Error
	return inv, err
}

// attachTenantNames decorates invoice rows for the console without leaking the
// tenant API key. It is safe to call with a single row.
func (a *app) attachTenantNames(invoices []Invoice) {
	if len(invoices) == 0 {
		return
	}
	ids := make([]uint, 0, len(invoices))
	seen := make(map[uint]bool)
	for _, inv := range invoices {
		if !seen[inv.TenantID] {
			seen[inv.TenantID] = true
			ids = append(ids, inv.TenantID)
		}
	}
	var tenants []Tenant
	if err := a.db.Select("id", "name").Where("id IN ?", ids).Find(&tenants).Error; err != nil {
		return
	}
	names := make(map[uint]string, len(tenants))
	for _, t := range tenants {
		names[t.ID] = t.Name
	}
	for i := range invoices {
		invoices[i].TenantName = names[invoices[i].TenantID]
	}
}

// ensureNoCreditedRef refuses to credit a tenant twice for one invoice or
// transaction, even when the first credit came from a different endpoint.
func (a *app) ensureNoCreditedRef(tx *gorm.DB, tenantID uint, invoiceRef, transactionID string) error {
	var credited BillingEvent
	dup := tx.Where("tenant_id = ? AND status = ? AND "+
		"((? <> '' AND invoice_ref = ?) OR (? <> '' AND transaction_id = ?))",
		tenantID, billingStatusCredited,
		invoiceRef, invoiceRef, transactionID, transactionID).First(&credited)
	if dup.Error == nil {
		return fmt.Errorf("%w by event %d", errAlreadyCredited, credited.ID)
	}
	if !errors.Is(dup.Error, gorm.ErrRecordNotFound) {
		return dup.Error
	}
	return nil
}

// handleInvoices lists real manual invoices. Admin key sees all (optionally
// filtered by tenant_id/status); tenant key sees only its own rows, which keeps
// the DMS admin proxy on GATEWAY_API_KEY working unchanged.
func (a *app) handleInvoices(w http.ResponseWriter, r *http.Request) {
	var tenantID uint
	if a.adminOK(r) {
		if raw := strings.TrimSpace(r.URL.Query().Get("tenant_id")); raw != "" {
			id, err := strconv.ParseUint(raw, 10, 64)
			if err != nil || id == 0 {
				writeErr(w, http.StatusBadRequest, "invalid tenant_id")
				return
			}
			tenantID = uint(id)
		}
	} else {
		t, err := a.tenantFor(r)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "invalid tenant key")
			return
		}
		tenantID = t.ID
	}

	q := a.db.Order("created_at desc").Limit(500)
	if tenantID != 0 {
		q = q.Where("tenant_id = ?", tenantID)
	}
	if status := strings.TrimSpace(r.URL.Query().Get("status")); status != "" {
		q = q.Where("status = ?", status)
	}
	var invoices []Invoice
	if err := q.Find(&invoices).Error; err != nil {
		log.Printf("[invoices] list failed: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not list invoices")
		return
	}
	a.attachTenantNames(invoices)
	// `invoices` preserves the shape of the old DMS proxy placeholder; `data`
	// is the shape used by the vendor console and newer callers.
	writeJSON(w, http.StatusOK, map[string]any{"data": invoices, "invoices": invoices})
}

// handleCreateInvoice creates a draft. Nothing is charged or credited yet;
// issuing and sending are separate operator actions.
func (a *app) handleCreateInvoice(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var req struct {
		Ref          string             `json:"ref"`
		TenantID     uint               `json:"tenant_id"`
		TenantKey    string             `json:"tenant_key"`
		AmountMicro  int64              `json:"amount_micro"`
		Currency     string             `json:"currency"`
		ExchangeRate int64              `json:"exchange_rate"`
		PeriodStart  string             `json:"period_start"`
		PeriodEnd    string             `json:"period_end"`
		DueDate      string             `json:"due_date"`
		Lines        []invoiceLineInput `json:"lines"`
		Note         string             `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		generated, err := a.autoInvoiceRef()
		if err != nil {
			log.Printf("[invoices] ref generation failed: %v", err)
			writeErr(w, http.StatusInternalServerError, "could not generate invoice ref")
			return
		}
		ref = generated
	} else if !invoiceRefRE.MatchString(ref) {
		writeErr(w, http.StatusBadRequest, "ref must be 3-128 characters: letters, digits, '.', '_', ':', '-'")
		return
	}
	t, err := a.tenantFromRefs(req.TenantID, req.TenantKey)
	if err != nil {
		if errors.Is(err, errTenantRefRequired) {
			writeErr(w, http.StatusBadRequest, err.Error())
		} else if errors.Is(err, gorm.ErrRecordNotFound) {
			writeErr(w, http.StatusNotFound, "tenant not found")
		} else {
			writeErr(w, http.StatusInternalServerError, "could not load tenant")
		}
		return
	}
	lines, lineTotal, err := normalizeInvoiceLines(req.Lines)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	amount := req.AmountMicro
	if len(lines) > 0 {
		if amount > 0 && amount != lineTotal {
			writeErr(w, http.StatusBadRequest, "amount_micro does not match the sum of lines")
			return
		}
		amount = lineTotal
	}
	if amount <= 0 {
		writeErr(w, http.StatusBadRequest, "amount_micro must be positive")
		return
	}
	currency, err := normalizeInvoiceCurrency(req.Currency)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rate := req.ExchangeRate
	if currency == invoiceCurrencyIDR && rate == 0 { rate = a.idrPerUSD }
	credit, effectiveRate, err := invoiceCreditAmount(amount, currency, rate)
	if err != nil { writeErr(w, http.StatusBadRequest, err.Error()); return }
	tokenCreditsMicro := credit * a.idrPerUSD
	if currency == invoiceCurrencyIDR { tokenCreditsMicro = amount } // 1 IDR micro = 1 credit micro
	for _, d := range []string{req.PeriodStart, req.PeriodEnd, req.DueDate} {
		if !validInvoiceDate(d) { writeErr(w, http.StatusBadRequest, "dates must be YYYY-MM-DD"); return }
	}
	if req.PeriodStart != "" && req.PeriodEnd != "" && req.PeriodStart > req.PeriodEnd { writeErr(w, http.StatusBadRequest, "period_start must not be after period_end"); return }
	var existing Invoice
	if a.db.Where("ref = ?", ref).First(&existing).Error == nil { writeErr(w, http.StatusConflict, "invoice ref already exists"); return }
	inv := Invoice{Ref: ref, TenantID: t.ID, Status: invoiceStatusDraft, Kind: invoiceKindManual, Currency: currency, AmountMicro: amount, ExchangeRate: effectiveRate, CreditAmountMicro: credit, TokenCreditsMicro: tokenCreditsMicro, PeriodStart: strings.TrimSpace(req.PeriodStart), PeriodEnd: strings.TrimSpace(req.PeriodEnd), DueDate: strings.TrimSpace(req.DueDate), Lines: lines, Note: strings.TrimSpace(req.Note)}
	if err := a.db.Create(&inv).Error; err != nil {
		log.Printf("[invoices] create failed: ref=%s err=%v", ref, err)
		writeErr(w, http.StatusInternalServerError, "could not create invoice")
		return
	}
	inv.TenantName = a.tenantNameByID(inv.TenantID)
	log.Printf("[invoices] created ref=%s tenant=%d amount_micro=%d", inv.Ref, inv.TenantID, inv.AmountMicro)
	writeJSON(w, http.StatusCreated, inv)
}

// handleGetInvoice is the admin/console detail endpoint used by the printable
// view. It never returns another tenant's API key.
func (a *app) handleGetInvoice(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	inv, err := a.loadInvoiceByRef(r.PathValue("ref"))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeErr(w, http.StatusNotFound, "invoice not found")
		} else {
			writeErr(w, http.StatusInternalServerError, "could not load invoice")
		}
		return
	}
	inv.TenantName = a.tenantNameByID(inv.TenantID)
	writeJSON(w, http.StatusOK, inv)
}

// handleInvoiceByRef is the tenant-facing counterpart. A tenant key can only
// read an invoice whose tenant_id matches its own key.
func (a *app) handleInvoiceByRef(w http.ResponseWriter, r *http.Request) {
	t, err := a.tenantFor(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid tenant key")
		return
	}
	var inv Invoice
	err = a.db.Where("ref = ? AND tenant_id = ?", r.PathValue("ref"), t.ID).First(&inv).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeErr(w, http.StatusNotFound, "invoice not found")
		} else {
			writeErr(w, http.StatusInternalServerError, "could not load invoice")
		}
		return
	}
	inv.TenantName = a.tenantNameByID(inv.TenantID)
	writeJSON(w, http.StatusOK, inv)
}

func (a *app) handleSendInvoice(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	// Serialize with markInvoicePaid so a send/void cannot land between its
	// load and the conditional status update that commits the credit.
	a.mu.Lock()
	defer a.mu.Unlock()
	inv, err := a.loadInvoiceByRef(r.PathValue("ref"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "invoice not found")
		return
	}
	changed := false
	if inv.Status != invoiceStatusSent {
		if inv.Status != invoiceStatusDraft {
			writeErr(w, http.StatusConflict, "only a draft invoice can be sent")
			return
		}
		now := time.Now().UTC()
		res := a.db.Model(&Invoice{}).
			Where("id = ? AND status = ?", inv.ID, invoiceStatusDraft).
			Updates(map[string]any{"status": invoiceStatusSent, "sent_at": now})
		if res.Error != nil {
			writeErr(w, http.StatusInternalServerError, "could not send invoice")
			return
		}
		if res.RowsAffected == 0 {
			inv, _ = a.loadInvoiceByRef(inv.Ref)
			writeJSON(w, http.StatusOK, map[string]any{"invoice": inv, "changed": false})
			return
		}
		inv.Status, inv.SentAt, changed = invoiceStatusSent, &now, true
	}
	inv.TenantName = a.tenantNameByID(inv.TenantID)
	writeJSON(w, http.StatusOK, map[string]any{"invoice": inv, "changed": changed})
}

func (a *app) handleVoidInvoice(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	// See handleSendInvoice: all invoice state transitions share this lock.
	a.mu.Lock()
	defer a.mu.Unlock()
	inv, err := a.loadInvoiceByRef(r.PathValue("ref"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "invoice not found")
		return
	}
	changed := false
	if inv.Status != invoiceStatusVoid {
		if inv.Status == invoiceStatusPaid {
			writeErr(w, http.StatusConflict, "a paid invoice cannot be voided")
			return
		}
		now := time.Now().UTC()
		res := a.db.Model(&Invoice{}).
			Where("id = ? AND status IN ?", inv.ID, []string{invoiceStatusDraft, invoiceStatusSent}).
			Updates(map[string]any{"status": invoiceStatusVoid, "void_at": now})
		if res.Error != nil {
			writeErr(w, http.StatusInternalServerError, "could not void invoice")
			return
		}
		if res.RowsAffected == 0 {
			inv, _ = a.loadInvoiceByRef(inv.Ref)
			writeJSON(w, http.StatusOK, map[string]any{"invoice": inv, "changed": false})
			return
		}
		inv.Status, inv.VoidAt, changed = invoiceStatusVoid, &now, true
	}
	inv.TenantName = a.tenantNameByID(inv.TenantID)
	writeJSON(w, http.StatusOK, map[string]any{"invoice": inv, "changed": changed})
}

func (a *app) settleEventTx(tx *gorm.DB, tenantID uint, externalRef, kind string, amount int64, extra BillingEvent) (BillingEvent, bool, error) {
	now := time.Now().UTC()
	ev := BillingEvent{TenantID: tenantID, ExternalRef: externalRef, Kind: kind, AmountMicro: amount, TokenCreditsMicro: extra.TokenCreditsMicro, Currency: extra.Currency, Status: billingStatusCredited, InvoiceRef: extra.InvoiceRef, TransactionID: extra.TransactionID, ProofURL: extra.ProofURL, Note: extra.Note, CreditedAt: &now}
	if ev.Currency == "" { ev.Currency = "IDR" }
	ins := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "external_ref"}}, DoNothing: true}).Create(&ev)
	if ins.Error != nil {
		return BillingEvent{}, false, ins.Error
	}
	if ins.RowsAffected == 1 {
		return ev, true, nil
	}
	if err := tx.Where("external_ref = ?", externalRef).First(&ev).Error; err != nil {
		return BillingEvent{}, false, err
	}
	return ev, false, nil
}

// markInvoicePaid settles or credits an invoice exactly once in a single
// transaction. Manual/subscription prepaid invoices credit token balance.
// Overage invoices settle postpaid debt and must not credit prepaid balance.
func (a *app) markInvoicePaid(ref, transactionID, proofURL, note string) (Invoice, bool, int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	var inv Invoice
	changed := false
	err := a.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("ref = ?", strings.TrimSpace(ref)).First(&inv).Error; err != nil {
			return err
		}
		if inv.Status == invoiceStatusPaid {
			return nil
		}
		if inv.Status != invoiceStatusDraft && inv.Status != invoiceStatusSent {
			return errInvoiceNotPayable
		}
		if inv.Kind == "" {
			inv.Kind = invoiceKindManual
		}
		if inv.CreditAmountMicro <= 0 && inv.Kind != invoiceKindOverage {
			credit, rate, err := invoiceCreditAmount(inv.AmountMicro, inv.Currency, inv.ExchangeRate)
			if err != nil {
				return err
			}
			inv.CreditAmountMicro, inv.ExchangeRate = credit, rate
		}
		txID := strings.TrimSpace(transactionID)
		if err := a.ensureNoCreditedRef(tx, inv.TenantID, inv.Ref, txID); err != nil {
			return err
		}
		externalRef := fmt.Sprintf("credit:%d:invoice:%s", inv.TenantID, inv.Ref)
		extra := BillingEvent{InvoiceRef: inv.Ref, TransactionID: txID, ProofURL: strings.TrimSpace(proofURL), Note: invoiceAuditNote(strings.TrimSpace(note), inv), TokenCreditsMicro: inv.TokenCreditsMicro, Currency: inv.Currency}
		var ev BillingEvent
		var fresh bool
		var err error
		if inv.Kind == invoiceKindOverage {
			amt := inv.SettlementAmountMicro
			if amt <= 0 { amt = inv.CreditAmountMicro }
			if amt <= 0 { amt = inv.AmountMicro }
			if extra.TokenCreditsMicro <= 0 { extra.TokenCreditsMicro = amt * a.idrPerUSD }
			ev, fresh, err = a.settleEventTx(tx, inv.TenantID, externalRef, billingKindDebtSettlement, amt, extra)
		} else {
			ev, fresh, err = a.creditEventTx(tx, inv.TenantID, externalRef, billingKindInvoice, inv.CreditAmountMicro, extra)
		}
		if err != nil {
			return err
		}
		expectedAmt := inv.CreditAmountMicro
		if inv.Kind == invoiceKindOverage {
			expectedAmt = inv.SettlementAmountMicro
			if expectedAmt <= 0 {
				expectedAmt = inv.CreditAmountMicro
			}
			if expectedAmt <= 0 {
				expectedAmt = inv.AmountMicro
			}
		}
		if !fresh && (ev.TenantID != inv.TenantID || ev.AmountMicro != expectedAmt) {
			return fmt.Errorf("%w with a different amount", errAlreadyCredited)
		}
		eventID := ev.ID
		now := time.Now().UTC()
		updates := map[string]any{
			"status":           invoiceStatusPaid,
			"paid_at":          now,
			"billing_event_id": eventID,
		}
		res := tx.Model(&Invoice{}).
			Where("id = ? AND status IN ?", inv.ID, []string{invoiceStatusDraft, invoiceStatusSent}).
			Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("invoice changed before payment: %w", errInvoiceNotPayable)
		}
		if inv.Kind == invoiceKindOverage {
			tx.Model(&UsageRecord{}).
				Where("tenant_id = ? AND billed_invoice_id = ? AND charge_status = ?", inv.TenantID, inv.ID, chargeStatusPostpaid).
				Update("billed_at", now)
		}
		inv.Status, inv.PaidAt, inv.BillingEventID = invoiceStatusPaid, &now, &eventID
		changed = fresh
		return nil
	})
	return inv, changed, a.tenantBalanceByID(inv.TenantID), err
}

func (a *app) monthBoundsUTC(t time.Time) (start, end time.Time, period string) {
	u := t.UTC()
	start = time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	end = start.AddDate(0, 1, 0)
	period = start.Format("2006-01")
	return
}

type overageAgg struct {
	Model        string
	Kind         string
	InputTokens  int64
	OutputTokens int64
	AmountMicro  int64
	Calls        int64
}

func (a *app) generateOverageInvoiceForTenant(tenant Tenant, period time.Time) (*Invoice, bool, error) {
	start, end, periodKey := a.monthBoundsUTC(period)
	ref := fmt.Sprintf("OVG-%d-%s", tenant.ID, periodKey)

	var existing Invoice
	err := a.db.Where("ref = ?", ref).First(&existing).Error
	if err == nil {
		a.attachTenantNames([]Invoice{existing})
		return &existing, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, err
	}

	var aggs []overageAgg
	if err := a.db.Model(&UsageRecord{}).
		Select("model, kind, COALESCE(SUM(input_tokens),0) as input_tokens, COALESCE(SUM(output_tokens),0) as output_tokens, COALESCE(SUM(attempted_cost_micro - cost_micro),0) as amount_micro, COUNT(*) as calls").
		Where("tenant_id = ? AND charge_status = ? AND billed_invoice_id IS NULL AND created_at >= ? AND created_at < ?", tenant.ID, chargeStatusPostpaid, start, end).
		Group("model, kind").
		Order("model asc, kind asc").
		Scan(&aggs).Error; err != nil {
		return nil, false, err
	}

	var total int64
	lines := make([]InvoiceLine, 0, len(aggs))
	for _, g := range aggs {
		if g.AmountMicro <= 0 {
			continue
		}
		total += g.AmountMicro
		desc := fmt.Sprintf("Postpaid overage %s %s (%s): in=%d out=%d calls=%d", periodKey, g.Model, g.Kind, g.InputTokens, g.OutputTokens, g.Calls)
		lines = append(lines, InvoiceLine{Description: desc, Quantity: 1, UnitAmountMicro: g.AmountMicro, AmountMicro: g.AmountMicro})
	}
	if total <= 0 || len(lines) == 0 {
		return nil, false, nil
	}

	var created *Invoice
	err = a.db.Transaction(func(tx *gorm.DB) error {
		var dup Invoice
		if err := tx.Where("ref = ?", ref).First(&dup).Error; err == nil {
			created = &dup
			return nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		var creditSum int64
		tx.Model(&UsageRecord{}).Where("tenant_id = ? AND charge_status = ? AND billed_invoice_id IS NULL AND created_at >= ? AND created_at < ?", tenant.ID, chargeStatusPostpaid, start, end).Select("COALESCE(SUM(token_credits_micro),0)").Scan(&creditSum)
		if creditSum <= 0 { creditSum = total * a.idrPerUSD }
		for i := range lines { lines[i].UnitAmountMicro = lines[i].UnitAmountMicro * a.idrPerUSD; lines[i].AmountMicro = lines[i].AmountMicro * a.idrPerUSD }
		inv := Invoice{Ref: ref, TenantID: tenant.ID, Status: invoiceStatusDraft, Kind: invoiceKindOverage, Currency: invoiceCurrencyIDR, AmountMicro: creditSum, ExchangeRate: a.idrPerUSD, CreditAmountMicro: 0, TokenCreditsMicro: creditSum, SettlementAmountMicro: creditSum, PeriodStart: start.Format("2006-01-02"), PeriodEnd: end.AddDate(0, 0, -1).Format("2006-01-02"), Lines: lines, Note: fmt.Sprintf("Postpaid token overage for %s", periodKey)}
		if err := tx.Create(&inv).Error; err != nil {
			return err
		}
		res := tx.Model(&UsageRecord{}).
			Where("tenant_id = ? AND charge_status = ? AND billed_invoice_id IS NULL AND created_at >= ? AND created_at < ?", tenant.ID, chargeStatusPostpaid, start, end).
			Updates(map[string]any{"billed_invoice_id": inv.ID})
		if res.Error != nil {
			return res.Error
		}
		created = &inv
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if created == nil {
		return nil, false, nil
	}
	changed := created.Ref == ref && created.Status == invoiceStatusDraft
	// if it was pre-existing, changed should be false
	var check Invoice
	if err := a.db.Where("ref = ?", ref).First(&check).Error; err == nil {
		// treat as changed only when we just created it (no billed records before?) best-effort: compare CreatedAt
		changed = check.CreatedAt.After(time.Now().Add(-2*time.Second))
		created = &check
	}
	a.attachTenantNames([]Invoice{*created})
	return created, changed, nil
}

func (a *app) handleGenerateOverageInvoices(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var req struct {
		Period   string `json:"period"` // YYYY-MM, defaults to previous month
		TenantID uint   `json:"tenant_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	period := time.Now().UTC().AddDate(0, -1, 0)
	if strings.TrimSpace(req.Period) != "" {
		p, err := time.Parse("2006-01", strings.TrimSpace(req.Period))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "period must be YYYY-MM")
			return
		}
		period = p
	}
	q := a.db.Model(&Tenant{}).Preload("Subscription").Where("enabled = ?", true)
	if req.TenantID != 0 {
		q = q.Where("id = ?", req.TenantID)
	}
	var tenants []Tenant
	if err := q.Find(&tenants).Error; err != nil {
		writeErr(w, http.StatusInternalServerError, "could not list tenants")
		return
	}
	created := []Invoice{}
	skipped := 0
	for _, t := range tenants {
		sub := t.Subscription
		if sub == nil || sub.BillingMode != billingModePostpaidOverage {
			continue
		}
		inv, changed, err := a.generateOverageInvoiceForTenant(t, period)
		if err != nil {
			log.Printf("[invoices] overage generate failed tenant=%d period=%s err=%v", t.ID, period.Format("2006-01"), err)
			writeErr(w, http.StatusInternalServerError, "could not generate overage invoices")
			return
		}
		if inv == nil {
			skipped++
			continue
		}
		if changed {
			created = append(created, *inv)
		} else {
			// existing or unchanged - still report as existing? keep simple
			created = append(created, *inv)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": created, "period": period.Format("2006-01"), "skipped": skipped})
}

func (a *app) handleMarkInvoicePaid(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	var req struct {
		Transaction string `json:"transaction_id"`
		ProofURL    string `json:"proof_url"`
		Note        string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	inv, changed, balance, err := a.markInvoicePaid(r.PathValue("ref"), req.Transaction, req.ProofURL, req.Note)
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			writeErr(w, http.StatusNotFound, "invoice not found")
		case errors.Is(err, errAlreadyCredited), errors.Is(err, errInvoiceNotPayable):
			writeErr(w, http.StatusConflict, err.Error())
		default:
			log.Printf("[invoices] mark-paid failed: ref=%s err=%v", r.PathValue("ref"), err)
			writeErr(w, http.StatusInternalServerError, "could not mark invoice paid")
		}
		return
	}
	inv.TenantName = a.tenantNameByID(inv.TenantID)
	log.Printf("[invoices] mark-paid ref=%s tenant=%d changed=%t", inv.Ref, inv.TenantID, changed)
	writeJSON(w, http.StatusOK, map[string]any{
		"invoice":       inv,
		"changed":       changed,
		"balance_micro": balance,
	})
}
