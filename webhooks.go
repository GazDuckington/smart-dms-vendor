package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"gorm.io/gorm"
)

type WebhookURL struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	TenantID  uint      `gorm:"not null" json:"tenant_id"`
	URL       string    `gorm:"not null" json:"url"`
	Secret    string    `gorm:"not null" json:"-"`
	Enabled   bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

func (WebhookURL) TableName() string { return "webhook_urls" }

type AlertLog struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	TenantID   uint      `gorm:"not null" json:"tenant_id"`
	WebhookID  *uint     `json:"webhook_id,omitempty"`
	Event      string    `gorm:"not null" json:"event"`
	Payload    string    `gorm:"not null" json:"payload"`
	HTTPStatus *int      `json:"http_status,omitempty"`
	ErrorMsg   string    `json:"error_msg,omitempty"`
	SentAt     time.Time `gorm:"index" json:"sent_at"`
}

func (AlertLog) TableName() string { return "alert_logs" }

type WebhookService struct {
	db *gorm.DB
}

func NewWebhookService(db *gorm.DB) *WebhookService {
	return &WebhookService{db: db}
}

func (s *WebhookService) RegisterWebhook(tenantID uint, url string) (*WebhookURL, error) {
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, err
	}
	secret := base64.RawURLEncoding.EncodeToString(secretBytes)
	w := &WebhookURL{
		TenantID: tenantID,
		URL:      url,
		Secret:   secret,
		Enabled:  true,
	}
	if err := s.db.Create(w).Error; err != nil {
		return nil, err
	}
	return w, nil
}

func (s *WebhookService) ListWebhooks(tenantID uint) ([]WebhookURL, error) {
	var hooks []WebhookURL
	err := s.db.Where("tenant_id = ?", tenantID).Find(&hooks).Error
	return hooks, err
}

func (s *WebhookService) DeleteWebhook(id uint) error {
	return s.db.Delete(&WebhookURL{}, id).Error
}

func (s *WebhookService) CheckAndAlert(tenant *Tenant, balance, threshold int64) {
	hookURLs, err := s.ListWebhooks(tenant.ID)
	if err != nil || len(hookURLs) == 0 {
		return
	}

	usagePct := 0.0
	sub := subscriptionForTenant(s.db, tenant)
	if sub != nil && sub.MonthlyInputTokens > 0 {
		monthStart := time.Now().UTC()
		monthStart = time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
		var inToks int64
		s.db.Model(&UsageRecord{}).
			Select("COALESCE(SUM(input_tokens),0)").
			Where("tenant_id = ? AND created_at >= ?", tenant.ID, monthStart).
			Row().Scan(&inToks)
		usagePct = float64(inToks) / float64(sub.MonthlyInputTokens) * 100
	}

	thresholds := []int{50, 80, 95, 100}
	var triggeredThreshold int
	for _, t := range thresholds {
		if int(usagePct) >= t {
			triggeredThreshold = t
		}
	}

	if triggeredThreshold == 0 {
		return
	}

	// Check we've already alerted for this threshold this month.
	monthStart := time.Now().UTC()
	monthStart = time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
	eventName := fmt.Sprintf("quota_threshold_%d", triggeredThreshold)
	var prevCount int64
	s.db.Model(&AlertLog{}).
		Where("tenant_id = ? AND event = ? AND sent_at >= ?", tenant.ID, eventName, monthStart).
		Count(&prevCount)
	if prevCount > 0 {
		return
	}

	payload := map[string]any{
		"event":        eventName,
		"tenant_id":    tenant.ID,
		"tenant_name":  tenant.Name,
		"usage_pct":    usagePct,
		"threshold":    triggeredThreshold,
		"balance_micro": balance,
		"alerted_at":   time.Now().UTC().Format(time.RFC3339),
	}
	bodyBytes, _ := json.Marshal(payload)
	bodyStr := string(bodyBytes)

	for _, hook := range hookURLs {
		if !hook.Enabled {
			continue
		}
		go s.dispatch(hook, eventName, bodyStr, payload)
	}
}

func (s *WebhookService) dispatch(hook WebhookURL, event, body string, payload map[string]any) {
	mac := hmac.New(sha256.New, []byte(hook.Secret))
	mac.Write([]byte(body))
	sig := hex.EncodeToString(mac.Sum(nil))

	req, err := http.NewRequest(http.MethodPost, hook.URL, nil)
	if err != nil {
		s.recordFailure(hook.TenantID, &hook.ID, event, body, 0, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature", sig)
	req.Body = io.NopCloser(strReader(body))

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		s.recordFailure(hook.TenantID, &hook.ID, event, body, 0, err.Error())
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	s.recordSuccess(hook.TenantID, &hook.ID, event, body, resp.StatusCode)
}

func (s *WebhookService) recordSuccess(tenantID uint, hookID *uint, event, body string, status int) {
	s.db.Create(&AlertLog{
		TenantID:   tenantID,
		WebhookID:  hookID,
		Event:      event,
		Payload:    body,
		HTTPStatus: &status,
	})
}

func (s *WebhookService) recordFailure(tenantID uint, hookID *uint, event, body string, status int, errMsg string) {
	log.Printf("[Webhook] dispatch failed: tenant=%d event=%s err=%s", tenantID, event, errMsg)
	if status == 0 {
		s.db.Create(&AlertLog{
			TenantID:  tenantID,
			WebhookID: hookID,
			Event:     event,
			Payload:   body,
			ErrorMsg:  errMsg,
		})
	} else {
		s.db.Create(&AlertLog{
			TenantID:   tenantID,
			WebhookID:  hookID,
			Event:      event,
			Payload:    body,
			HTTPStatus: &status,
			ErrorMsg:   errMsg,
		})
	}
}

func subscriptionForTenant(db *gorm.DB, t *Tenant) *Subscription {
	if t.SubscriptionID == nil {
		return nil
	}
	var s Subscription
	if err := db.First(&s, *t.SubscriptionID).Error; err != nil {
		return nil
	}
	return &s
}

type strReaderImpl struct {
	s string
	i int
}

func (r *strReaderImpl) Read(p []byte) (n int, err error) {
	if r.i >= len(r.s) {
		return 0, io.EOF
	}
	n = copy(p, r.s[r.i:])
	r.i += n
	return
}

func strReader(s string) io.Reader {
	return &strReaderImpl{s: s}
}