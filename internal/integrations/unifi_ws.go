package integrations

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// WatchEvents connects to UniFi's local controller WebSocket event stream when local credentials
// are configured and triggers debounced live telemetry refreshes on device/client/event pushes.
// If local credentials are omitted, WatchEvents returns immediately and periodic v1 polling handles updates.
func (u *UniFiProvider) WatchEvents(ctx context.Context, client *http.Client, cfg store.Integration, notify func()) {
	if !hasUniFiLocalCreds(cfg) || notify == nil {
		return
	}
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}

	backoff := 2 * time.Second
	const maxBackoff = 60 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		connectedDur := u.watchEventsOnce(ctx, client, cfg, notify)
		if ctx.Err() != nil {
			return
		}
		if connectedDur > 30*time.Second {
			backoff = 2 * time.Second
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (u *UniFiProvider) watchEventsOnce(ctx context.Context, client *http.Client, cfg store.Integration, notify func()) time.Duration {
	_, _, siteInternalRef, err := u.resolveBaseAndSite(ctx, client, cfg)
	if err != nil {
		siteInternalRef = strings.TrimSpace(cfg.SiteRef)
		if siteInternalRef == "" || isUUID(siteInternalRef) {
			siteInternalRef = "default"
		}
	}

	loginCtx, cancelLogin := context.WithTimeout(ctx, 10*time.Second)
	cs, err := u.loginClassic(loginCtx, client, cfg, siteInternalRef)
	cancelLogin()
	if err != nil {
		return 0
	}

	wsURL := cs.root + cs.wsPrefix + url.PathEscape(cs.siteRef) + "/events"
	headers := make(http.Header)
	if cookie := cs.cookieHeader(); cookie != "" {
		headers.Set("Cookie", cookie)
	}
	if cs.csrfToken != "" {
		headers.Set("X-Csrf-Token", cs.csrfToken)
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
	ws, err := dialWSWithHeaders(dialCtx, wsURL, cfg.InsecureTLS, false, headers)
	cancelDial()
	if err != nil {
		return 0
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.Close()
		case <-done:
		}
	}()
	defer func() { _ = ws.Close() }()

	startedAt := time.Now()
	var lastNotify time.Time
	const minNotifyGap = 1500 * time.Millisecond

	for {
		if ctx.Err() != nil {
			return time.Since(startedAt)
		}
		readCtx, cancelRead := context.WithTimeout(ctx, 90*time.Second)
		msg, err := ws.ReadText(readCtx)
		cancelRead()
		if err != nil {
			return time.Since(startedAt)
		}
		if !isRelevantUniFiWSEvent(string(msg)) {
			continue
		}
		if time.Since(lastNotify) >= minNotifyGap {
			lastNotify = time.Now()
			notify()
		}
	}
}

func isRelevantUniFiWSEvent(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || s == "pong" {
		return false
	}
	var env struct {
		Meta struct {
			Message string `json:"message"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(s), &env); err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(env.Meta.Message)) {
	case "device:sync", "sta:sync", "events", "alarm:sync", "networkconf:sync":
		return true
	default:
		return false
	}
}
