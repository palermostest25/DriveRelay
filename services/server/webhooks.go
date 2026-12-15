package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/palermostest25/DriveRelay/packages/store"
)

func (a *App) listWebhooks(w http.ResponseWriter, r *http.Request) {
	whs, err := a.db.ListWebhooks(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	if whs == nil {
		whs = []*store.Webhook{}
	}
	writeJSON(w, 200, whs)
}

func (a *App) createWebhook(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string `json:"name"`
		URL     string `json:"url"`
		Secret  string `json:"secret"`
		Events  string `json:"events"`
		Enabled *bool  `json:"enabled"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.URL = strings.TrimSpace(req.URL)
	if req.Name == "" || req.URL == "" {
		writeErr(w, 400, "name and url are required")
		return
	}
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeErr(w, 400, "url must be a valid http(s) URL")
		return
	}
	encSecret := ""
	if req.Secret != "" {
		encSecret, err = a.secrets.Seal([]byte(req.Secret))
		if err != nil {
			a.fail(w, err)
			return
		}
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	wh := &store.Webhook{Name: req.Name, URL: req.URL, SecretEnc: encSecret, Events: strings.TrimSpace(req.Events), Enabled: enabled}
	if err := a.db.CreateWebhook(r.Context(), wh); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 201, wh)
}

func (a *App) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	if err := a.db.DeleteWebhook(r.Context(), r.PathValue("id")); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(204)
}

func (a *App) listWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	ds, err := a.db.ListWebhookDeliveries(r.Context(), r.PathValue("id"), 30)
	if err != nil {
		a.fail(w, err)
		return
	}
	if ds == nil {
		ds = []*store.WebhookDelivery{}
	}
	writeJSON(w, 200, ds)
}

func (a *App) testWebhook(w http.ResponseWriter, r *http.Request) {
	whs, err := a.db.ListWebhooks(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	var target *store.Webhook
	for _, wh := range whs {
		if wh.ID == r.PathValue("id") {
			target = wh
			break
		}
	}
	if target == nil {
		writeErr(w, 404, "not found")
		return
	}
	ev := &store.Event{ID: 0, TS: time.Now().Unix(), Type: "webhook.test", Data: json.RawMessage(`{"message":"test delivery from DriveRelay"}`)}
	del := a.deliverWebhookOnce(r.Context(), target, ev, 1)
	_ = a.db.AddWebhookDelivery(r.Context(), del)
	writeJSON(w, 200, del)
}

func (a *App) dispatchWebhooks(e *store.Event) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		whs, err := a.db.ListWebhooks(ctx)
		if err != nil || len(whs) == 0 {
			return
		}
		for _, wh := range whs {
			if !wh.Enabled || !webhookMatches(wh.Events, e.Type) {
				continue
			}
			go a.deliverWithRetry(wh, e)
		}
	}()
}

func webhookMatches(filter, eventType string) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" || filter == "*" {
		return true
	}
	for _, part := range strings.Split(filter, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || p == eventType {
			return true
		}
		if strings.HasSuffix(p, ".*") && strings.HasPrefix(eventType, strings.TrimSuffix(p, "*")) {
			return true
		}
	}
	return false
}

func (a *App) deliverWithRetry(wh *store.Webhook, e *store.Event) {
	delays := []time.Duration{0, 2 * time.Second, 8 * time.Second}
	for i, d := range delays {
		if d > 0 {
			time.Sleep(d)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		del := a.deliverWebhookOnce(ctx, wh, e, i+1)
		_ = a.db.AddWebhookDelivery(ctx, del)
		cancel()
		if del.Error == "" && del.StatusCode >= 200 && del.StatusCode < 300 {
			return
		}
	}
}

func (a *App) deliverWebhookOnce(ctx context.Context, wh *store.Webhook, e *store.Event, attempt int) *store.WebhookDelivery {
	del := &store.WebhookDelivery{WebhookID: wh.ID, EventType: e.Type, Attempt: attempt}
	body, _ := json.Marshal(e)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wh.URL, bytes.NewReader(body))
	if err != nil {
		del.Error = err.Error()
		return del
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "DriveRelay-Webhook/"+a.cfg.Version)
	req.Header.Set("X-DriveRelay-Event", e.Type)
	req.Header.Set("X-DriveRelay-Delivery", fmt.Sprintf("%d", e.ID))
	if wh.SecretEnc != "" {
		if sec, err := a.secrets.Open(wh.SecretEnc); err == nil && len(sec) > 0 {
			mac := hmac.New(sha256.New, sec)
			mac.Write(body)
			req.Header.Set("X-DriveRelay-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		del.Error = err.Error()
		return del
	}
	resp.Body.Close()
	del.StatusCode = resp.StatusCode
	if resp.StatusCode >= 400 {
		del.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return del
}
