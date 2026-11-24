package main

import (
	"time"
)

// ---------------------------------------------------------------------------
// Persistence (SQLite). A single-file DB keeps the gateway self-contained: no
// extra database service. Tenants, their prepaid balance and the metering
// ledger all live here. The vendor console (future) reads the same store.
// ---------------------------------------------------------------------------

// Subscription is a vendor-defined class (plan) that dictates how many tokens a
// tenant may consume per calendar month. 0 means unlimited for that direction.
// The allotment is a SOFT monthly cap enforced at the gateway; the tenant's
// prepaid Balance stays the hard cap on spend. The operator manages classes in
// the gateway's admin console (superadmin UI).
type Subscription struct {
	ID                  uint      `gorm:"primaryKey" json:"id"`
	Name                string    `gorm:"uniqueIndex;not null" json:"name"`
	MonthlyInputTokens  int64     `gorm:"not null;default:0" json:"monthly_input_tokens"`
	MonthlyOutputTokens int64     `gorm:"not null;default:0" json:"monthly_output_tokens"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

func (Subscription) TableName() string { return "subscriptions" }

// Tenant is a paying customer. Key is the bearer credential each DMS instance
// presents on every AI call. Balance is in micro-US dollars (1e6 = $1.00) so
// all arithmetic stays in integers. SubscriptionID points at the class that
// dictates the tenant's monthly token allotment (nil = no class / unlimited).
// AllowedOrigins is the tenant's browser origin allow-list (domains or
// IP:port). For an ENABLED tenant these origins are merged into the gateway's
// effective CORS allow-list automatically, so no separate global config is
// needed. API keys still gate every endpoint; CORS controls browsers only.
type Tenant struct {
	ID             uint          `gorm:"primaryKey" json:"id"`
	Name           string        `gorm:"not null" json:"name"`
	Key            string        `gorm:"uniqueIndex;not null" json:"key"`
	Balance        int64         `gorm:"not null" json:"balance_micro"`
	Enabled        bool          `gorm:"not null;default:true" json:"enabled"`
	SubscriptionID *uint         `json:"subscription_id,omitempty"`
	Subscription   *Subscription `gorm:"foreignKey:SubscriptionID;constraint:OnDelete:SET NULL" json:"subscription,omitempty"`
	AllowedOrigins []string      `gorm:"type:text;serializer:json" json:"allowed_origins"`
	CreatedAt      time.Time     `json:"created_at"`
	UpdatedAt      time.Time     `json:"updated_at"`
}

func (Tenant) TableName() string { return "tenants" }

// UsageRecord is one metered AI call: model, token counts and the cost it
// consumed from the tenant balance. AttemptedCostMicro is what the call would
// have cost at the time; ChargeStatus records whether the balance actually
// covered it. CostMicro stays 0 for an unpaid call so balance arithmetic and
// existing invoices remain correct, but the ledger no longer silently drops
// the attempted amount.
type UsageRecord struct {
	ID                 uint      `gorm:"primaryKey" json:"id"`
	TenantID           uint      `gorm:"index;not null" json:"tenant_id"`
	Model              string    `gorm:"not null" json:"model"`
	Kind               string    `gorm:"not null" json:"kind"` // chat | embed
	InputTokens        int64     `gorm:"not null" json:"input_tokens"`
	OutputTokens       int64     `gorm:"not null" json:"output_tokens"`
	CostMicro          int64     `gorm:"not null" json:"cost_micro"`
	AttemptedCostMicro int64     `gorm:"not null;default:0" json:"attempted_cost_micro"`
	ChargeStatus       string    `gorm:"not null;default:paid" json:"charge_status"` // paid | insufficient
	CreatedAt          time.Time `gorm:"index" json:"created_at"`
}

func (UsageRecord) TableName() string { return "usage_records" }

// BillingEvent is an idempotency/approval record for prepaid credits. A unique
// ExternalRef makes repeated top-ups or payment notifications safe; tenant-
// submitted proof lands as pending until an operator approves it, while a
// trusted admin-submitted proof is credited immediately.
type BillingEvent struct {
	ID            uint       `gorm:"primaryKey" json:"id"`
	ExternalRef   string     `gorm:"uniqueIndex;not null" json:"external_ref"`
	TenantID      uint       `gorm:"index;not null" json:"tenant_id"`
	Kind          string     `gorm:"not null" json:"kind"` // topup | payment_proof
	AmountMicro   int64      `gorm:"not null" json:"amount_micro"`
	Status        string     `gorm:"not null;default:pending" json:"status"` // pending | credited
	InvoiceRef    string     `json:"invoice_ref,omitempty"`
	TransactionID string     `json:"transaction_id,omitempty"`
	ProofURL      string     `json:"proof_url,omitempty"`
	Note          string     `json:"note,omitempty"`
	CreatedAt     time.Time  `gorm:"index" json:"created_at"`
	CreditedAt    *time.Time `json:"credited_at,omitempty"`
}

func (BillingEvent) TableName() string { return "billing_events" }
