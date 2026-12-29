package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// deliveryBackoff spaces out retries of one notification; the last step repeats.
var deliveryBackoff = []time.Duration{
	2 * time.Second, 10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute,
}

// deliveryGiveUp is how old a notification may get before it's no longer worth sending.
const deliveryGiveUp = 24 * time.Hour

// errRejected marks a notification the receiver will never accept, however often it's sent.
var errRejected = errors.New("rejected")

func (r *Runner) deliverLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		r.deliverDue(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.deliverCh:
		}
	}
}

// deliverDue sends every queued notification that is due at now.
func (r *Runner) deliverDue(ctx context.Context, now time.Time) {
	for ctx.Err() == nil {
		due, err := r.store.DueAlertDeliveries(ctx, now)
		if err != nil {
			r.logger.Warn("list queued notifications", "err", err)
			return
		}
		if len(due) == 0 {
			return
		}
		for _, d := range due {
			if err := r.deliver(ctx, d, now); err != nil {
				if ctx.Err() == nil {
					r.logger.Error("update notification queue", "err", err)
				}
				return
			}
		}
	}
}

func (r *Runner) deliver(ctx context.Context, d store.AlertDelivery, now time.Time) error {
	sendErr := r.sendWebhook(ctx, d.Webhook, d.Severity, d.Title, d.Message, d.CreatedAt)
	if ctx.Err() != nil {
		return ctx.Err() // shutting down: the notification stays queued
	}
	if sendErr == nil {
		return r.store.FinishAlertDelivery(ctx, d, "")
	}
	if errors.Is(sendErr, errRejected) || now.Sub(d.CreatedAt) >= deliveryGiveUp {
		r.logger.Error("gave up on notification", "webhook", d.Webhook.Name, "title", d.Title, "err", sendErr)
		return r.store.FinishAlertDelivery(ctx, d, sendErr.Error())
	}
	if d.Attempts == 0 {
		r.logger.Warn("notification not delivered, will retry", "webhook", d.Webhook.Name, "title", d.Title, "err", sendErr)
	}
	wait := deliveryBackoff[min(d.Attempts, len(deliveryBackoff)-1)]
	return r.store.RetryAlertDelivery(ctx, d, sendErr.Error(), now.Add(wait))
}

// TestWebhook sends a test notification to h and returns any delivery or HTTP status error.
func (r *Runner) TestWebhook(ctx context.Context, h store.AlertWebhook) error {
	return r.sendWebhook(ctx, h, "info", "Backplane Test Alert", fmt.Sprintf("Webhook %q is configured and reachable.", h.Name), time.Now())
}

func (r *Runner) sendWebhook(ctx context.Context, h store.AlertWebhook, severity, title, message string, at time.Time) error {
	stamp := at.UTC().Format(time.RFC3339)
	// Discord rejects embeds over its limits (256 and 4096 characters).
	title, message = truncateRunes(title, 200), truncateRunes(message, 2000)
	var payload any
	if h.Kind == "discord" {
		color := 0xf59e0b
		switch severity {
		case "critical":
			color = 0xef4444
		case "info":
			color = 0x22c55e
		}
		payload = map[string]any{
			"embeds": []map[string]any{{
				"title": title, "description": message, "color": color, "timestamp": stamp,
			}},
		}
	} else {
		payload = map[string]any{
			"severity": severity, "title": title, "message": message, "timestamp": stamp,
		}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(b))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Close = true // Go logs what a target sends after its answer, if the connection stays open
	// The address usually holds a key, so neither the target of a redirect nor the reason of a failure
	// may tell it.
	parts := store.AddressParts(req.URL)
	client := *r.client
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		next.Header.Del("Referer")
		next.Close = true
		parts = append(parts, store.AddressParts(next.URL)...)
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		// Go names the host, which a bad redirect can add the path to, and quotes an answer that isn't HTTP.
		err = store.SafeReason(h.URL, store.WithoutURL(err))
		parts = slices.DeleteFunc(parts, func(p string) bool { return strings.Contains(req.URL.Hostname(), p) })
		if repeatsAny(err.Error(), parts) {
			return errors.New(noDetails)
		}
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	err = fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	if text := strings.TrimSpace(string(raw)); repeatsAny(text, parts) {
		err = fmt.Errorf("%w: %s", err, noDetails)
	} else if text != "" {
		err = fmt.Errorf("%w: %s", err, truncateRunes(text, 160))
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return errors.Join(errRejected, err)
	}
	return err
}

const noDetails = "no details, because they repeat a part of the webhook's address"

// repeatsAny reports whether text holds one of parts, also if it is written for HTML.
func repeatsAny(text string, parts []string) bool {
	return store.Repeats(text+html.UnescapeString(text), parts...)
}

func truncateRunes(s string, limit int) string {
	if rs := []rune(s); len(rs) > limit {
		return string(rs[:limit-1]) + "…"
	}
	return s
}
