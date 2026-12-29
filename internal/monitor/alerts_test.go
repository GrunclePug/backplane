package monitor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func newAlertEnv(t *testing.T) (*store.Store, *Runner, store.Integration) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "alerts.db")
	storetest.Create(t, path)
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	site, err := st.CreateSite(t.Context(), "Home", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(t.Context(), store.Integration{
		SiteID: site.ID, Name: "nas", Kind: "prometheus", BaseURL: "http://192.0.2.9:9100", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(st, events.NewBroker(), slog.New(slog.NewTextHandler(io.Discard, nil)), 30*time.Second, 24*time.Hour)
	return st, r, it
}

func openTitles(t *testing.T, st *store.Store) string {
	t.Helper()
	alerts, err := st.ListAlerts(t.Context(), 50)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, a := range alerts {
		if a.ResolvedAt == nil {
			titles = append(titles, a.Title)
		}
	}
	return strings.Join(titles, "; ")
}

func TestIntegrationIncidentsFollowCurrentState(t *testing.T) {
	type snap = integrations.IntegrationSnapshot
	offline := []store.LiveDevice{{ExternalID: "sw1", Name: "switch", State: "offline"}}
	online := []store.LiveDevice{{ExternalID: "sw1", Name: "switch", State: "online"}}
	damaged := []store.LivePool{{PoolName: "apps", Status: "ONLINE", Healthy: false, Detail: "data corruption"}}

	steps := []struct {
		name string
		snap snap
		want string
	}{
		{"a device already offline at the first poll", snap{Devices: offline}, "switch is offline"},
		{"one failed poll changes nothing", snap{Failures: 1, LastError: "timeout"}, "switch is offline"},
		{"three failed polls", snap{Failures: 3, LastError: "timeout"}, "Can't reach nas; switch is offline"},
		{"a partial answer without the device", snap{PartialErrors: []string{"devices: 500"}}, "switch is offline"},
		{"a partial answer with the device back", snap{Devices: online, PartialErrors: []string{"clients: 500"}}, ""},
		{"a damaged pool that still says online", snap{Devices: online, Pools: damaged}, "Storage pool apps has errors"},
		{"an alert from the source itself", snap{Devices: online, Alerts: []store.LiveAlert{{ID: "u1", Severity: "warning", Text: "Certificate expires"}}}, "Alert from nas"},
		{"everything healthy", snap{Devices: online}, ""},
	}
	st, r, it := newAlertEnv(t)
	for _, s := range steps {
		// Twice, because an unchanged problem must not open a second incident.
		r.HandleIntegrationPoll(t.Context(), it, s.snap)
		r.HandleIntegrationPoll(t.Context(), it, s.snap)
		if got := openTitles(t, st); got != s.want {
			t.Fatalf("%s: open incidents = %q, want %q", s.name, got, s.want)
		}
	}
}

func TestManagerReportsFailedPolls(t *testing.T) {
	st, r, _ := newAlertEnv(t)
	var down atomic.Bool
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "node_memory_MemTotal_bytes 100\nnode_memory_MemAvailable_bytes 50\nnode_uname_info{nodename=\"h\"} 1\n")
	}))
	defer src.Close()
	sites, err := st.ListSites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(t.Context(), store.Integration{SiteID: sites[0].ID, Name: "server", Kind: "prometheus", BaseURL: src.URL, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	m := integrations.NewManager(st, integrations.NewLiveStore(), nil, r.logger, 15*time.Second)
	m.SetPollHandler(r.HandleIntegrationPoll)
	poll := func(wantErr bool) {
		t.Helper()
		if err := m.SyncOne(t.Context(), it); (err != nil) != wantErr {
			t.Fatalf("poll error = %v, want error %v", err, wantErr)
		}
	}

	poll(false)
	down.Store(true)
	poll(true)
	poll(true)
	if got := openTitles(t, st); got != "" {
		t.Fatalf("two failed polls opened %q", got)
	}
	poll(true)
	if got := openTitles(t, st); got != "Can't reach server" {
		t.Fatalf("three failed polls opened %q", got)
	}
	for _, d := range m.Live().ListDevices(it.ID) {
		if d.ShownState() != "stale" {
			t.Fatalf("device of an unreachable source is shown as %q", d.ShownState())
		}
	}
	down.Store(false)
	poll(false)
	if got := openTitles(t, st); got != "" {
		t.Fatalf("still open after recovery: %q", got)
	}
}

func TestNotificationsSurviveWebhookOutage(t *testing.T) {
	st, r, it := newAlertEnv(t)
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	var mu sync.Mutex
	var got []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if code := int(status.Load()); code != http.StatusOK {
			http.Error(w, "no", code)
			return
		}
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		got = append(got, string(body))
		mu.Unlock()
	}))
	defer hook.Close()
	if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", hook.URL, ""); err != nil {
		t.Fatal(err)
	}
	webhook := func() store.AlertWebhook {
		t.Helper()
		hooks, err := st.ListAlertWebhooks(t.Context())
		if err != nil || len(hooks) != 1 {
			t.Fatalf("webhooks = %v, %v", hooks, err)
		}
		return hooks[0]
	}

	// The problem starts and ends while the webhook is down.
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Devices: []store.LiveDevice{{ExternalID: "a", Name: "switch", State: "offline"}}})
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Devices: []store.LiveDevice{{ExternalID: "a", Name: "switch", State: "online"}}})
	r.deliverDue(t.Context(), time.Now())
	if h := webhook(); h.Pending != 2 || !strings.Contains(h.LastError, "503") {
		t.Fatalf("during the outage: pending=%d error=%q", h.Pending, h.LastError)
	}

	// A new Runner has nothing in memory, as after a restart.
	r = NewRunner(st, nil, r.logger, 30*time.Second, 24*time.Hour)
	status.Store(http.StatusOK)
	r.deliverDue(t.Context(), time.Now().Add(time.Hour))
	if len(got) != 2 || !strings.Contains(got[0], `"switch is offline"`) || !strings.Contains(got[1], `"Resolved: switch is offline"`) {
		t.Fatalf("delivered %q, want the problem and then its recovery", got)
	}
	if h := webhook(); h.Pending != 0 || h.LastError != "" {
		t.Fatalf("after recovery: pending=%d error=%q", h.Pending, h.LastError)
	}

	// A notification the receiver refuses must not hold up the next one.
	status.Store(http.StatusBadRequest)
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Failures: 3, LastError: "x"})
	r.deliverDue(t.Context(), time.Now())
	if h := webhook(); h.Pending != 0 || !strings.Contains(h.LastError, "400") {
		t.Fatalf("after a refusal: pending=%d error=%q", h.Pending, h.LastError)
	}
}

func TestWebhookErrorHidesItsAddress(t *testing.T) {
	const (
		token  = "aZ3-kQ9_vR7xLm2WpT5c"
		path   = "/api/webhooks/1318402277451239476/" + token
		signIn = "robot:hunter2/x"
	)
	page := func(answer http.HandlerFunc) func(*testing.T) string {
		return func(t *testing.T) string {
			srv := httptest.NewServer(answer)
			t.Cleanup(srv.Close)
			return srv.URL
		}
	}
	says := func(status int, text func(r *http.Request) string) func(*testing.T) string {
		return page(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, text(r))
		})
	}
	plain := func(text string) func(*http.Request) string { return func(*http.Request) string { return text } }
	const hidden = "no details, because they repeat a part of the webhook's address"

	for _, tc := range []struct {
		name   string
		target func(*testing.T) string
		path   string
		want   string // the error
	}{
		{"the path", says(404, func(r *http.Request) string { return "Cannot POST " + r.URL.Path }), path, "webhook returned HTTP 404: " + hidden},
		{"the path, refused for good", says(400, func(r *http.Request) string { return "Cannot POST " + r.URL.Path }), path, "rejected\nwebhook returned HTTP 400: " + hidden},
		{"the path where the text is cut", says(404, func(r *http.Request) string { return strings.Repeat("-", 120) + r.URL.Path }), path, "webhook returned HTTP 404: " + hidden},
		{"a key that the page cuts short", says(404, plain("no hook "+token[:10]+"...")), path, "webhook returned HTTP 404: " + hidden},
		{"a short topic", says(403, func(r *http.Request) string { return "no access to " + r.URL.Path[1:] }), "/tüb&1", "webhook returned HTTP 403: " + hidden},
		{"a short topic as it was sent", says(403, func(r *http.Request) string { return "no access to " + r.RequestURI }), "/tüb&1", "webhook returned HTTP 403: " + hidden},
		{"a short topic in HTML", says(403, func(r *http.Request) string { return "no access to " + html.EscapeString(r.URL.Path[1:]) }), "/tüb&1", "webhook returned HTTP 403: " + hidden},
		{"a value of the query", says(401, func(r *http.Request) string { return "wrong token " + r.URL.Query().Get("token") }), "/message?token=k7%2Fq2", "webhook returned HTTP 401: " + hidden},
		{"a query that is only a key", says(401, func(r *http.Request) string { return "wrong token " + r.URL.RawQuery }), "/message?" + token, "webhook returned HTTP 401: " + hidden},
		{"the sign-in", says(401, func(r *http.Request) string { return r.Header.Get("Authorization") }), "/", "webhook returned HTTP 401: " + hidden},
		{"the password", says(401, func(r *http.Request) string { _, password, _ := r.BasicAuth(); return password }), "/", "webhook returned HTTP 401: " + hidden},
		{"the address after a redirect", page(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/short" {
				http.Redirect(w, r, path, http.StatusTemporaryRedirect)
				return
			}
			http.Error(w, "Cannot POST "+r.URL.Path, 404)
		}), "/short", "webhook returned HTTP 404: " + hidden},
		{"an answer that isn't HTTP", func(t *testing.T) string {
			return rawServer(t, func(line string) string { return line + "\r\n\r\n" })
		}, path, hidden},
		{"nobody there", func(*testing.T) string { return "http://127.0.0.1:1" }, path, "dial tcp 127.0.0.1:1: connect: connection refused"},

		// What the receiver has to say itself stays.
		{"Discord doesn't know it", says(404, plain(`{"message": "Unknown Webhook", "code": 10015}`)), path, `webhook returned HTTP 404: {"message": "Unknown Webhook", "code": 10015}`},
		{"Discord doesn't know its token", says(401, plain(`{"message": "Invalid Webhook Token", "code": 50027}`)), path, `webhook returned HTTP 401: {"message": "Invalid Webhook Token", "code": 50027}`},
		{"Discord has enough", says(429, plain(`{"message": "You are being rate limited.", "retry_after": 0.529, "global": false}`)), path, `webhook returned HTTP 429: {"message": "You are being rate limited.", "retry_after": 0.529, "global": false}`},
		{"a short word that is in the path", says(401, plain("Invalid api key, v1 needs 1")), "/api/v1/" + token + "?up=1", "webhook returned HTTP 401: Invalid api key, v1 needs 1"},
		{"ntfy refuses it", says(403, plain(`{"code":40301,"http":403,"error":"forbidden","link":"https://ntfy.sh/docs/publish/#authentication"}`)), "/rack-7h2k", `webhook returned HTTP 403: {"code":40301,"http":403,"error":"forbidden","link":"https://ntfy.sh/docs/publish/#authentication"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, r, it := newAlertEnv(t)
			var out bytes.Buffer
			r.logger = slog.New(slog.NewTextHandler(&out, nil))
			address := strings.Replace(tc.target(t), "//", "//"+strings.Replace(signIn, "/", "%2F", 1)+"@", 1) + tc.path
			if err := st.CreateAlertWebhook(t.Context(), "chat", "discord", address, ""); err != nil {
				t.Fatal(err)
			}
			r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Failures: 3, LastError: "x"})
			r.deliverDue(t.Context(), time.Now())
			hooks, err := st.ListAlertWebhooks(t.Context())
			if err != nil || len(hooks) != 1 {
				t.Fatalf("webhooks = %v, %v", hooks, err)
			}
			if hooks[0].LastError != tc.want {
				t.Errorf("stored %q\n  want %q", hooks[0].LastError, tc.want)
			}
			if err := r.TestWebhook(t.Context(), hooks[0]); err == nil || err.Error() != tc.want {
				t.Errorf("the test says %v\n         want %q", err, tc.want)
			}
			if want := "err=" + strconv.Quote(tc.want); !strings.Contains(out.String(), want) {
				t.Errorf("logged %s\n  want %s", out.String(), want)
			}
		})
	}
}

// rawServer answers each request with what answer makes of its first line, which doesn't have to be HTTP.
func rawServer(t *testing.T, answer func(line string) string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if req, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_, _ = io.WriteString(c, answer(req.Method+" "+req.RequestURI+" HTTP/1.1"))
				_, _ = c.Read(make([]byte, 1)) // until the other side closes the connection
			}
			_ = c.Close()
		}
	}()
	return "http://" + l.Addr().String()
}

// On a connection that stays open, net/http logs what comes after an answer.
func TestTextAfterTheAnswerIsNotLogged(t *testing.T) {
	var out syncBuffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	_, r, _ := newAlertEnv(t)
	hook := rawServer(t, func(line string) string {
		status := "204 No Content"
		if strings.Contains(line, "/first/") {
			status = "307 Temporary Redirect\r\nLocation: /then/secret-token\r\nContent-Length: 0"
		}
		return "HTTP/1.1 " + status + "\r\n\r\nCannot " + line
	})
	if err := r.TestWebhook(t.Context(), store.AlertWebhook{Name: "chat", Kind: "generic", URL: hook + "/first/secret-token"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := out.String(); got != "" {
		t.Fatalf("logged %q", got)
	}
}

// The reason why a host isn't found names it, and a part of the key can end up in its name.
func TestUnknownHostHidesTheKey(t *testing.T) {
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://ntfy.example"+r.URL.Path[1:]) // a "/" is missing
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer hook.Close()
	_, r, _ := newAlertEnv(t)
	r.client.Transport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		if host == "ntfy" {
			return new(net.Dialer).DialContext(ctx, network, hook.Listener.Addr().String())
		}
		return nil, &net.OpError{Op: "dial", Net: network, Err: &net.DNSError{Err: "no such host", Name: host}}
	}}
	for address, want := range map[string]string{
		"http://ntfy/rack-7h2k":                   "no details, because they repeat a part of the webhook's address",
		"http://ntfy/ntfy-7h2k":                   "no details, because they repeat a part of the webhook's address",
		"https://c2VjcmV0/a2V5@ntfy.example/rack": "no details, because the address may hold a password. In a password, write / as %2F and @ as %40",
		"https://rack.example/rack":               "dial tcp: lookup rack.example: no such host",
	} {
		if err := r.TestWebhook(t.Context(), store.AlertWebhook{Name: "chat", Kind: "generic", URL: address}); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", address, err, want)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Go names the address that a redirect came from to the one it leads to.
func TestRedirectDoesNotTellTheWebhook(t *testing.T) {
	var got http.Header
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header }))
	defer other.Close()
	hook := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer hook.Close()

	_, r, _ := newAlertEnv(t)
	if err := r.TestWebhook(t.Context(), store.AlertWebhook{Name: "chat", Kind: "generic", URL: hook.URL + "/hooks/secret-token"}); err != nil {
		t.Fatal(err)
	}
	if got == nil || strings.Contains(fmt.Sprint(got), "secret-token") {
		t.Fatalf("the other server got %v, want a request without the webhook's address", got)
	}
}

// Go follows most redirects with a GET, which leaves the notification behind and often gets a 200.
func TestRedirectKeepsTheNotification(t *testing.T) {
	const key = "7f3a9c2e5b714d8e"
	for _, tc := range []struct {
		name     string
		address  string // where the webhook points to
		status   int
		location string
		want     string // the reason why it's still queued, or "" if it was delivered
	}{
		{"http instead of https", "http://chat.example/hooks/" + key, 301, "https://chat.example/hooks/" + key, "its address has to start with https://"},
		{"another host", "http://chat.example/hooks/" + key, 301, "https://new.example/hooks/" + key, "its address has moved to new.example, so enter the new one"},
		{"another path", "http://chat.example/hooks/" + key, 301, "/hooks/" + key + "/", "its address has moved to another one on the same host, so enter the new one"},
		{"a sign-in page", "http://chat.example/hooks/" + key, 302, "http://login.example/?next=" + key, "it leads to login.example instead of taking the message, so check the address"},
		{"a sign-in page for a form", "http://chat.example/hooks/" + key, 303, "http://login.example/?next=" + key, "it leads to login.example instead of taking the message, so check the address"},
		{"a page on the same host", "http://chat.example/hooks/" + key, 303, "/login", "it leads to chat.example instead of taking the message, so check the address"},
		{"a host that repeats the key", "http://chat.example/hooks/" + key, 301, "http://" + key + ".example/", noDetails},
		{"nowhere", "http://chat.example/hooks/" + key, 302, "", "webhook returned HTTP 302"},
		{"the POST stays", "http://chat.example/hooks/" + key, 308, "https://new.example/hooks/" + key, ""},
		{"Google Apps Script has run", "http://script.google.com/macros/s/" + key + "/exec", 302, "http://script.googleusercontent.com/macros/echo", ""},
		{"Google asks to sign in", "http://script.google.com/macros/s/" + key + "/exec", 302, "http://accounts.google.com/ServiceLogin", "it leads to accounts.google.com instead of taking the message, so check the address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, r, it := newAlertEnv(t)
			r.client.Transport = roundTripper(func(req *http.Request) *http.Response {
				rec := httptest.NewRecorder()
				if req.URL.String() == tc.address {
					if tc.location != "" {
						rec.Header().Set("Location", tc.location)
					}
					rec.WriteHeader(tc.status)
				} else if req.Method != http.MethodPost || req.ContentLength <= 0 {
					t.Errorf("%s %s got no notification", req.Method, req.URL.Host)
				}
				return rec.Result()
			})
			if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", tc.address, ""); err != nil {
				t.Fatal(err)
			}
			r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Failures: 3, LastError: "x"})
			r.deliverDue(t.Context(), time.Now())
			hooks, err := st.ListAlertWebhooks(t.Context())
			if err != nil || len(hooks) != 1 {
				t.Fatalf("webhooks = %v, %v", hooks, err)
			}
			waiting := 0
			if tc.want != "" {
				waiting = 1
			}
			if h := hooks[0]; h.LastError != tc.want || h.Pending != waiting {
				t.Errorf("%d waiting because %q, want %d because %q", h.Pending, h.LastError, waiting, tc.want)
			}
		})
	}
}

type roundTripper func(*http.Request) *http.Response

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func TestRepeatedKeyStaysOutOfAlerts(t *testing.T) {
	const key = "7f3a9c2e-5b71-4d8e-9a60-c01be2d4f583"
	// Something in between refuses every request and shows what it got.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_ = r.Header.Write(w)
	}))
	defer proxy.Close()

	for _, cfg := range []store.Integration{
		{Kind: "unifi", BaseURL: proxy.URL, APIKey: key},
		{Kind: "unifi", BaseURL: strings.Replace(proxy.URL, "//", "//admin:hunter2@", 1)},
		{Kind: "proxmox", BaseURL: proxy.URL, APIKey: "root@pam!backplane=" + key},
	} {
		st, r, it := newAlertEnv(t)
		if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", "http://127.0.0.1:1/", ""); err != nil {
			t.Fatal(err)
		}
		cfg.ID, cfg.SiteID, cfg.Name = it.ID, it.SiteID, it.Name
		m := integrations.NewManager(st, integrations.NewLiveStore(), nil, r.logger, 15*time.Second)
		m.SetPollHandler(r.HandleIntegrationPoll)
		for range pollFailureThreshold {
			if err := m.SyncOne(t.Context(), cfg); err == nil {
				t.Fatal("the poll worked")
			}
		}
		saved, err := st.GetIntegration(t.Context(), it.ID)
		if err != nil {
			t.Fatal(err)
		}
		alerts, err := st.ListAlerts(t.Context(), 1)
		if err != nil || len(alerts) != 1 {
			t.Fatalf("alerts = %v, %v; want one", alerts, err)
		}
		due, err := st.DueAlertDeliveries(t.Context(), time.Now().Add(time.Minute))
		if err != nil || len(due) != 1 {
			t.Fatalf("notifications = %v, %v; want one", due, err)
		}
		for where, text := range map[string]string{"integration": saved.LastError, "incident": alerts[0].Message, "webhook": due[0].Message} {
			if !strings.HasSuffix(text, "returned 502: the answer isn't shown, because it repeats the key or password") {
				t.Errorf("%s at %s, %s: %q", cfg.Kind, cfg.BaseURL, where, text)
			}
		}
	}
}

func TestWebAlertHidesSignIn(t *testing.T) {
	st, r, _ := newAlertEnv(t)
	var up atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			panic(http.ErrAbortHandler)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	// Nothing sends this: the notifications stay queued, where the test reads them.
	if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", "http://127.0.0.1:1/", ""); err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProbe(t.Context(), store.Probe{
		Name: "App", Kind: "http", Target: "http://user:s3cret@" + host + "/health?key=s3cret",
		IntervalSec: 10, TimeoutMS: 2000, ExpectedStatus: 200, FailThreshold: 1, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.CheckOne(t.Context(), p)
	if p, err = st.GetProbe(t.Context(), p.ID); err != nil || p.LastError != "EOF" {
		t.Errorf("last error = %q, %v; want EOF", p.LastError, err)
	}
	up.Store(true)
	r.CheckOne(t.Context(), p)

	for _, want := range []string{srv.URL + ": EOF", srv.URL + " answered in "} {
		due, err := st.DueAlertDeliveries(t.Context(), time.Now().Add(time.Minute))
		if err != nil || len(due) != 1 {
			t.Fatalf("due notifications = %v, %v; want one", due, err)
		}
		if msg := due[0].Message; !strings.HasPrefix(msg, want) {
			t.Errorf("notification says %q, want it to start with %q", msg, want)
		}
		if err := st.FinishAlertDelivery(t.Context(), due[0], ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMistypedTargetStaysOutOfAlerts(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://"+r.Host+":bad/?"+r.URL.RawQuery)
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	for _, tc := range []struct{ kind, target, want string }{
		{"http", redirect.URL + "/?key=s3cret", redirect.URL + ": the answer points to an address that isn't a valid URL"},
		{"http", redirect.URL + "/s3cret/health", redirect.URL + ": the answer points to an address that isn't a valid URL"},
		{"http", "http://user:s3/cret@127.0.0.1", "App: the address isn't a valid URL"},
		{"http", "http://s3cret.invalid/x@127.0.0.1", "App: no details, because the address may hold a password. In a password, write / as %2F and @ as %40"},
		{"http", "http://user:s3#cret@127.0.0.1", "App: the address isn't a valid URL"},
		{"http", "http://user:s3%zzcret@127.0.0.1", "App: the address isn't a valid URL"},
		{"tcp", "http://user:s3cret@127.0.0.1/?key=s3cret", "App: the target isn't host:port"},
		{"tcp", "127.0.0.1:1/health?key=s3cret", "App: the target isn't host:port"},
		{"tcp", "s3cret@127.0.0.1:1", "App: the target isn't host:port"},
		{"tcp", "127.0.0.1:1#s3cret", "App: the target isn't host:port"},
		{"icmp", "127.0.0.1#s3cret", "App: invalid character '#' in ICMP target"},
		{"icmp", "user:s3cret@127.0.0.1", "App: invalid character '@' in ICMP target"},
	} {
		st, r, _ := newAlertEnv(t)
		p, err := st.CreateProbe(t.Context(), store.Probe{Name: "App", Kind: tc.kind, Target: tc.target, TimeoutMS: 2000, FailThreshold: 1, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		r.CheckOne(t.Context(), p)
		alerts, err := st.ListAlerts(t.Context(), 1)
		if err != nil || len(alerts) != 1 {
			t.Fatalf("%s: alerts = %v, %v", tc.target, alerts, err)
		}
		if alerts[0].Message != tc.want {
			t.Errorf("%s: alert says %q, want %q", tc.target, alerts[0].Message, tc.want)
		}
	}
}

func TestIncidentEscalatesAndEndsWithItsMonitor(t *testing.T) {
	st, r, it := newAlertEnv(t)
	if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", "http://192.0.2.1/hook", ""); err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProbe(t.Context(), store.Probe{Name: "web", Kind: "tcp", Target: "127.0.0.1:1", FailThreshold: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Failures: 3, LastError: "x"})
	if res := r.CheckOne(t.Context(), p); res.Status != "down" {
		t.Fatalf("probe status = %q", res.Status)
	}
	if got := openTitles(t, st); got != "web is down; Can't reach nas" {
		t.Fatalf("open incidents = %q", got)
	}

	// Getting worse notifies again, and asks for attention again.
	inc := store.Incident{Key: "test:1", Severity: "warning", Source: "test", Title: "Slow"}
	for _, step := range []struct {
		severity string
		notified bool
	}{{"warning", true}, {"warning", false}, {"critical", true}, {"critical", false}, {"warning", false}} {
		inc.Severity = step.severity
		notified, err := st.OpenIncident(t.Context(), inc)
		if err != nil || notified != step.notified {
			t.Fatalf("%s: notified = %v, %v; want %v", step.severity, notified, err, step.notified)
		}
	}
	if resolved, err := st.ResolveIncident(t.Context(), "test:1", "Fine", ""); err != nil || !resolved {
		t.Fatalf("resolve = %v, %v", resolved, err)
	}

	if err := st.DeleteProbe(t.Context(), p.ID); err != nil {
		t.Fatal(err)
	}
	if got := openTitles(t, st); got != "Can't reach nas" {
		t.Fatalf("after deleting the probe: %q", got)
	}
	it.Enabled = false
	if err := st.UpdateIntegration(t.Context(), it); err != nil {
		t.Fatal(err)
	}
	if got := openTitles(t, st); got != "" {
		t.Fatalf("after turning the integration off: %q", got)
	}
}
