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

// seed provisions a default subscription class + tenant so a fresh deployment
// works out of the box. The key/initial balance come from env (provisioned per-
// customer in the real cloud console; env is the dev/self-managed equivalent).
func seed(db *gorm.DB) {
	var subs []Subscription
	db.Find(&subs)
	if len(subs) == 0 {
		s := Subscription{Name: "Dev", MonthlyInputTokens: 0, MonthlyOutputTokens: 0}
		if err := db.Create(&s).Error; err != nil {
			log.Fatalf("seed subscription Dev: %v", err)
		}
		subs = append(subs, s)
		for _, cls := range []Subscription{
			{Name: "Growth", MonthlyInputTokens: 100000000, MonthlyOutputTokens: 40000000},
			{Name: "Standard", MonthlyInputTokens: 300000000, MonthlyOutputTokens: 120000000},
			{Name: "Enterprise", MonthlyInputTokens: 1000000000, MonthlyOutputTokens: 500000000},
		} {
			if err := db.Create(&cls).Error; err != nil {
				log.Printf("seed subscription %s: %v", cls.Name, err)
			} else {
				subs = append(subs, cls)
			}
		}
		subs = append(subs, s)
		log.Printf("seeded default subscription class %q (unlimited tokens)", s.Name)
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
	balance := int64(10_000_000) // $10 default
	if v := os.Getenv("GATEWAY_DEFAULT_TENANT_BALANCE_MICRO"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			balance = n
		}
	}
	t := Tenant{Name: "Default", Key: key, Balance: balance, Enabled: true, SubscriptionID: &subs[0].ID}
	if err := db.Create(&t).Error; err != nil {
		log.Fatalf("seed tenant: %v", err)
	}
	log.Printf("seeded default tenant — key=%s balance=%d micro", key, balance)
}
