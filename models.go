package main

import (
	"time"
)

// ---------------------------------------------------------------------------
// Persistence (SQLite). A single-file DB keeps the gateway self-contained: no
// extra database service. Tenants, their prepaid balance and the metering
// ledger all live here. The vendor console (future) reads the same store.
// ---------------------------------------------------------------------------

// Tenant is a paying customer. Key is the bearer credential each DMS instance
// presents on every AI call. Balance is in micro-US dollars (1e6 = $1.00) so
// all arithmetic stays in integers.
type Tenant struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Name      string    `gorm:"not null" json:"name"`
	Key       string    `gorm:"uniqueIndex;not null" json:"key"`
	Balance   int64     `gorm:"not null" json:"balance_micro"`
	Enabled   bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (Tenant) TableName() string { return "tenants" }

// UsageRecord is one metered AI call: model, token counts and the cost it
// consumed from the tenant balance.
type UsageRecord struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	TenantID    uint      `gorm:"index;not null" json:"tenant_id"`
	Model       string    `gorm:"not null" json:"model"`
	Kind        string    `gorm:"not null" json:"kind"` // chat | embed
	InputTokens int64     `gorm:"not null" json:"input_tokens"`
	OutputTokens int64    `gorm:"not null" json:"output_tokens"`
	CostMicro   int64     `gorm:"not null" json:"cost_micro"`
	CreatedAt   time.Time `gorm:"index" json:"created_at"`
}

func (UsageRecord) TableName() string { return "usage_records" }