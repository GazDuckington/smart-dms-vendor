package main

import (
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	cfgPath := os.Getenv("GATEWAY_CONFIG_PATH")
	cfg, err := loadGatewayConfig(cfgPath)
	if err != nil {
		log.Fatalf("load gateway config: %v", err)
	}

	// Production runs on PostgreSQL (GATEWAY_DATABASE_URL, a postgres:// DSN)
	// so the schema is reachable from remote SQL tools over TCP. A bare file
	// path (GATEWAY_DB_PATH) is accepted as a SQLite fallback for `go run` /
	// tests. The schema itself is always owned by golang-migrate.
	dsn := getenv("GATEWAY_DATABASE_URL", getenv("GATEWAY_DB_PATH", "/data/gateway.db"))
	db, err := gorm.Open(openDB(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		log.Fatalf("open gateway db: %v", err)
	}
	// The schema is owned by golang-migrate (see migrations/ + `make migrate-up`
	// in this repo). Refuse to boot on an unmigrated DB instead of silently
	// AutoMigrating, so the operator keeps control of the DDL.
	if !db.Migrator().HasTable(&Subscription{}) ||
		!db.Migrator().HasTable(&Tenant{}) ||
		!db.Migrator().HasTable(&UsageRecord{}) ||
		!db.Migrator().HasTable(&BillingEvent{}) ||
		!db.Migrator().HasTable(&Invoice{}) {
		log.Fatal("gateway database schema missing — run `make migrate-up` in the smart-dms-vendor repo first")
	}
	seed(db)

	adminKey := os.Getenv("GATEWAY_ADMIN_KEY")
	if adminKey == "" {
		log.Fatal("GATEWAY_ADMIN_KEY is required")
	}

	idrPerUSD := cfg.Billing.IDRPerUSD
	if v := strings.TrimSpace(os.Getenv("GATEWAY_IDR_PER_USD")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			log.Fatalf("invalid GATEWAY_IDR_PER_USD: %q", v)
		}
		idrPerUSD = n
	}

	a := &app{
		db:          db,
		cfg:         cfg,
		adminKey:    adminKey,
		idrPerUSD:   idrPerUSD,
		trustedHost: strings.TrimSpace(getenv("GATEWAY_TRUSTED_HOST", "")),
		webhooks:    NewWebhookService(db),
	}
	port := getenv("PORT", "8091")
	addr := ":" + port
	log.Printf("ai-gateway listening on %s (db %s, %d models)", addr, dsn, len(cfg.Models))
	if err := http.ListenAndServe(addr, a.routes()); err != nil {
		log.Fatal(err)
	}
}

// openDB picks the GORM dialector for a DSN: postgres:// URLs use the
// PostgreSQL driver, anything else is treated as a SQLite file path.
func openDB(dsn string) gorm.Dialector {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return postgres.Open(dsn)
	}
	return sqlite.Open(dsn)
}

// seed provisions recommended AI-credits subscription products and a default
// tenant for fresh deployments. It also cleans legacy/test products so builds
// converge on the supported product set.
func seed(db *gorm.DB) {
	recommended := []Subscription{
		{Name: "Dev", BillingMode: billingModePrepaid, Currency: "IDR", MonthlyPriceMicro: 0, IncludedTokenCredits: 0, TokenPackPriceMicro: 0, TokenPackCredits: 0, OveragePriceMicroPerCredit: 1 * 1_000_000, OverageCreditLimitTokenMicro: 0},
		{Name: "Prepaid Wallet", BillingMode: billingModePrepaid, Currency: "IDR", MonthlyPriceMicro: 0, IncludedTokenCredits: 0, TokenPackPriceMicro: 100000 * 1_000_000, TokenPackCredits: 100000, OveragePriceMicroPerCredit: 1 * 1_000_000, OverageCreditLimitTokenMicro: 0},
		{Name: "Postpaid Monthly", BillingMode: billingModePostpaidOverage, Currency: "IDR", MonthlyPriceMicro: 0, IncludedTokenCredits: 0, TokenPackPriceMicro: 0, TokenPackCredits: 0, OveragePriceMicroPerCredit: 1 * 1_000_000, OverageCreditLimitTokenMicro: 5000000 * 1_000_000},
	}
	keep := map[string]bool{}
	for _, s := range recommended {
		keep[s.Name] = true
		var existing Subscription
		err := db.Where("name = ?", s.Name).First(&existing).Error
		if err != nil {
			if err2 := db.Create(&s).Error; err2 != nil {
				log.Printf("seed subscription %s: %v", s.Name, err2)
			} else {
				log.Printf("seeded subscription product %q", s.Name)
			}
			continue
		}
		updates := map[string]any{
			"billing_mode":                      s.BillingMode,
			"currency":                          s.Currency,
			"monthly_price_micro":               s.MonthlyPriceMicro,
			"included_token_credits":            s.IncludedTokenCredits,
			"token_pack_price_micro":            s.TokenPackPriceMicro,
			"token_pack_credits":                s.TokenPackCredits,
			"overage_price_micro_per_credit":    s.OveragePriceMicroPerCredit,
			"overage_credit_limit_token_micro":  s.OverageCreditLimitTokenMicro,
			"monthly_input_tokens":              int64(0),
			"monthly_output_tokens":             int64(0),
			"monthly_fee_micro":                 int64(0),
			"overage_credit_limit_micro":        int64(0),
		}
		if err := db.Model(&existing).Updates(updates).Error; err != nil {
			log.Printf("seed subscription update %s: %v", s.Name, err)
		}
	}

	// Resolve recommended IDs for tenant remap.
	var dev, prepaid, postpaid Subscription
	_ = db.Where("name = ?", "Dev").First(&dev).Error
	_ = db.Where("name = ?", "Prepaid Wallet").First(&prepaid).Error
	_ = db.Where("name = ?", "Postpaid Monthly").First(&postpaid).Error

	// Remap tenants on legacy/non-recommended products, then delete old products.
	var oldSubs []Subscription
	if err := db.Find(&oldSubs).Error; err == nil {
		for _, s := range oldSubs {
			if keep[s.Name] {
				continue
			}
			targetID := prepaid.ID
			if s.BillingMode == billingModePostpaidOverage && postpaid.ID != 0 {
				targetID = postpaid.ID
			} else if dev.ID != 0 && s.Name == "test" {
				targetID = dev.ID
			}
			if targetID != 0 {
				res := db.Model(&Tenant{}).Where("subscription_id = ?", s.ID).Update("subscription_id", targetID)
				if res.Error != nil {
					log.Printf("seed remap tenants from %q: %v", s.Name, res.Error)
				} else if res.RowsAffected > 0 {
					log.Printf("seed remapped %d tenant(s) from %q to subscription_id=%d", res.RowsAffected, s.Name, targetID)
				}
			}
			// Delete only when unreferenced; remap above should make it safe.
			var refs int64
			db.Model(&Tenant{}).Where("subscription_id = ?", s.ID).Count(&refs)
			if refs == 0 {
				if err := db.Delete(&Subscription{}, s.ID).Error; err != nil {
					log.Printf("seed delete subscription %q: %v", s.Name, err)
				} else {
					log.Printf("seed removed legacy subscription product %q", s.Name)
				}
			} else {
				log.Printf("seed kept legacy subscription %q: still referenced by %d tenant(s)", s.Name, refs)
			}
		}
	}

	var count int64
	db.Model(&Tenant{}).Count(&count)
	if count > 0 {
		return
	}
	key := genKey()
	if key == "" {
		log.Fatal("could not generate default tenant key")
	}
	balance := int64(10_000_000) // $10 legacy micro default
	if v := os.Getenv("GATEWAY_DEFAULT_TENANT_BALANCE_MICRO"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			balance = n
		}
	}
	t := Tenant{Name: "Default", Key: key, Balance: balance, BalanceTokenMicro: balance * 16000, Enabled: true}
	if dev.ID != 0 {
		t.SubscriptionID = &dev.ID
	}
	if err := db.Create(&t).Error; err != nil {
		log.Fatalf("seed tenant: %v", err)
	}
	log.Printf("seeded default tenant — key=%s balance=%d usd_micro balance_token_micro=%d", key, balance, t.BalanceTokenMicro)
}
