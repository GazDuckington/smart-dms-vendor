package main

import (
	"time"
)

// ---------------------------------------------------------------------------
// Persistence (SQLite). A single-file DB keeps the gateway self-contained: no
// extra database service. Tenants, their prepaid balance and the metering
// ledger all live here. The vendor console (future) reads the same store.
// ---------------------------------------------------------------------------

// Subscription is a vendor-defined class (plan) that gives a tenant a guaranteed
// monthly token allotment per calendar month. 0 means unlimited for that direction.
// The allotment is the included subscription quota enforced at the gateway; the
// tenant's prepaid token balance covers usage and can be replenished with token
// purchases. The operator manages classes in the gateway's admin console.
type Subscription struct {
	ID                        uint      `gorm:"primaryKey" json:"id"`
	Name                      string    `gorm:"uniqueIndex;not null" json:"name"`
	MonthlyInputTokens        int64     `gorm:"not null;default:0" json:"monthly_input_tokens"`  // legacy quota, 0=unlimited
	MonthlyOutputTokens       int64     `gorm:"not null;default:0" json:"monthly_output_tokens"` // legacy quota, 0=unlimited
	BillingMode               string    `gorm:"not null;default:prepaid" json:"billing_mode"`    // prepaid | postpaid_overage
	Currency                  string    `gorm:"not null;default:IDR" json:"currency"`
	MonthlyPriceMicro         int64     `gorm:"not null;default:0" json:"monthly_price_micro"`          // currency micro-units
	IncludedTokenCredits      int64     `gorm:"not null;default:0" json:"included_token_credits"`        // whole credits/month, 0=unlimited
	TokenPackPriceMicro       int64     `gorm:"not null;default:0" json:"token_pack_price_micro"`        // currency micro-units
	TokenPackCredits          int64     `gorm:"not null;default:0" json:"token_pack_credits"`           // whole credits per pack
	OveragePriceMicroPerCredit int64    `gorm:"not null;default:0" json:"overage_price_micro_per_credit"` // currency micro-units per credit
	MonthlyFeeMicro           int64     `gorm:"not null;default:0" json:"monthly_fee_micro"`             // legacy/internal
	OverageCreditLimitMicro        int64     `gorm:"not null;default:0" json:"overage_credit_limit_micro"`    // legacy/internal USD micro limit
	OverageCreditLimitTokenMicro   int64     `gorm:"not null;default:0" json:"overage_credit_limit_token_micro"` // 1_000_000 = 1 credit
	CreatedAt                 time.Time `json:"created_at"`
	UpdatedAt                 time.Time `json:"updated_at"`
}

func (Subscription) TableName() string { return "subscriptions" }

// Tenant is a paying customer. Key is the bearer credential each DMS instance
// presents on every AI call. Balance is in micro-US dollars (1e6 = $1.00) so
// all arithmetic stays in integers. SubscriptionID points at the class that
// dictates the tenant's guaranteed monthly token allotment (nil = no class / unlimited).
// AllowedOrigins is the tenant's browser origin allow-list (domains or
// IP:port). For an ENABLED tenant these origins are merged into the gateway's
// effective CORS allow-list automatically, so no separate global config is
// needed. API keys still gate every endpoint; CORS controls browsers only.
type Tenant struct {
	ID                      uint          `gorm:"primaryKey" json:"id"`
	Name                    string        `gorm:"not null" json:"name"`
	Key                     string        `gorm:"uniqueIndex;not null" json:"key"`
	Balance                 int64         `gorm:"not null" json:"balance_micro"` // legacy micro-USD
	BalanceTokenMicro       int64         `gorm:"not null;default:0" json:"balance_token_micro"` // 1_000_000 = 1 token credit
	Enabled                 bool          `gorm:"not null;default:true" json:"enabled"`
	SubscriptionID          *uint         `json:"subscription_id,omitempty"`
	Subscription            *Subscription `gorm:"foreignKey:SubscriptionID;constraint:OnDelete:SET NULL" json:"subscription,omitempty"`
	AllowedOrigins          []string      `gorm:"type:text;serializer:json" json:"allowed_origins"`
	OverageCreditLimitMicro      *int64        `json:"overage_credit_limit_micro,omitempty"` // legacy/internal USD micro limit
	OverageCreditLimitTokenMicro *int64        `json:"overage_credit_limit_token_micro,omitempty"` // 1_000_000 = 1 credit
	CreatedAt               time.Time     `json:"created_at"`
	UpdatedAt               time.Time     `json:"updated_at"`
}

func (Tenant) TableName() string { return "tenants" }

// UsageRecord is one metered AI call: model, token counts and the cost it
// consumed from the tenant balance. AttemptedCostMicro is what the call would
// have cost at the time; ChargeStatus records whether the balance actually
// covered it. CostMicro stays 0 for an unpaid call so balance arithmetic and
// existing invoices remain correct, but the ledger no longer silently drops
// the attempted amount.
type UsageRecord struct {
	ID                 uint       `gorm:"primaryKey" json:"id"`
	TenantID           uint       `gorm:"index;not null" json:"tenant_id"`
	Model              string     `gorm:"not null" json:"model"`
	Kind               string     `gorm:"not null" json:"kind"` // chat | embed
	InputTokens        int64      `gorm:"not null" json:"input_tokens"`
	OutputTokens       int64      `gorm:"not null" json:"output_tokens"`
	CostMicro          int64      `gorm:"not null" json:"cost_micro"` // legacy micro-USD
	AttemptedCostMicro int64      `gorm:"not null;default:0" json:"attempted_cost_micro"`
	TokenCreditsMicro  int64      `gorm:"not null;default:0" json:"token_credits_micro"` // 1_000_000 = 1 credit
	ChargeStatus       string     `gorm:"not null;default:paid" json:"charge_status"`   // paid | postpaid | insufficient
	BillingBucket      string     `gorm:"not null;default:prepaid" json:"billing_bucket"` // included | prepaid | overage | insufficient
	BilledInvoiceID    *uint      `json:"billed_invoice_id,omitempty"`
	BilledAt           *time.Time `json:"billed_at,omitempty"`
	CreatedAt          time.Time  `gorm:"index" json:"created_at"`
}

func (UsageRecord) TableName() string { return "usage_records" }

// BillingEvent is an idempotency/approval record for prepaid token credits. A
// unique ExternalRef makes repeated token purchases, payment notifications and
// invoice payments safe; tenant-submitted proof lands as pending until an
// operator approves it, while a trusted admin-submitted proof is credited
// immediately.
type BillingEvent struct {
	ID                uint       `gorm:"primaryKey" json:"id"`
	ExternalRef       string     `gorm:"uniqueIndex;not null" json:"external_ref"`
	TenantID          uint       `gorm:"index;not null" json:"tenant_id"`
	Kind              string     `gorm:"not null" json:"kind"` // token_purchase | payment_proof | invoice
	AmountMicro       int64      `gorm:"not null" json:"amount_micro"` // legacy micro-USD
	TokenCreditsMicro int64      `gorm:"not null;default:0" json:"token_credits_micro"`
	Currency          string     `gorm:"not null;default:IDR" json:"currency"`
	Status            string     `gorm:"not null;default:pending" json:"status"` // pending | credited
	InvoiceRef        string     `json:"invoice_ref,omitempty"`
	TransactionID     string     `json:"transaction_id,omitempty"`
	ProofURL          string     `json:"proof_url,omitempty"`
	Note              string     `json:"note,omitempty"`
	CreatedAt         time.Time  `gorm:"index" json:"created_at"`
	CreditedAt        *time.Time `json:"credited_at,omitempty"`
}

func (BillingEvent) TableName() string { return "billing_events" }

// InvoiceLine is one printable row on a manually issued invoice. AmountMicro is
// stored (not just computed) so a printed invoice stays stable even if the
// operator later edits a description.
type InvoiceLine struct {
	Description     string `json:"description"`
	Quantity        int64  `json:"quantity"`
	UnitAmountMicro int64  `json:"unit_amount_micro"`
	AmountMicro     int64  `json:"amount_micro"`
}

// Invoice is a vendor-issued bill for a tenant. Metering is automatic; issuing,
// sending and marking paid are operator actions. Marking an invoice paid uses
// the same idempotent credit ledger as trusted payment proofs, so the prepaid
// balance cannot be credited twice for one invoice.
type Invoice struct {
	ID                    uint          `gorm:"primaryKey" json:"id"`
	Ref                   string        `gorm:"uniqueIndex;not null" json:"ref"`
	TenantID              uint          `gorm:"index;not null" json:"tenant_id"`
	TenantName            string        `gorm:"-" json:"tenant_name,omitempty"`
	Status                string        `gorm:"not null;default:draft" json:"status"` // draft | sent | paid | void
	Kind                  string        `gorm:"not null;default:manual" json:"kind"`  // manual | overage | subscription
	Currency              string        `gorm:"not null;default:IDR" json:"currency"`
	AmountMicro           int64         `gorm:"not null" json:"amount_micro"`            // in Currency's micro-unit
	ExchangeRate          int64         `gorm:"not null;default:1" json:"exchange_rate"` // IDR per USD; 1 for USD
	CreditAmountMicro     int64         `gorm:"not null" json:"credit_amount_micro"`     // legacy micro-USD
	TokenCreditsMicro     int64         `gorm:"not null;default:0" json:"token_credits_micro"` // 1_000_000 = 1 credit
	SettlementAmountMicro int64         `gorm:"not null;default:0" json:"settlement_amount_micro"`
	PeriodStart           string        `json:"period_start,omitempty"` // YYYY-MM-DD
	PeriodEnd             string        `json:"period_end,omitempty"`   // YYYY-MM-DD
	DueDate               string        `json:"due_date,omitempty"`     // YYYY-MM-DD
	Lines                 []InvoiceLine `gorm:"type:text;serializer:json" json:"lines"`
	Note                  string        `gorm:"type:text" json:"note,omitempty"`
	BillingEventID        *uint         `json:"billing_event_id,omitempty"`
	CreatedAt             time.Time     `json:"created_at"`
	UpdatedAt             time.Time     `json:"updated_at"`
	SentAt                *time.Time    `json:"sent_at,omitempty"`
	PaidAt                *time.Time    `json:"paid_at,omitempty"`
	VoidAt                *time.Time    `json:"void_at,omitempty"`
}

func (Invoice) TableName() string { return "invoices" }
