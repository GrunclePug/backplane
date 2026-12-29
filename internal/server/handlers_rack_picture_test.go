package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRackPicture(t *testing.T) {
	t.Parallel()
	srv, _, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	get := func(path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	rec := get("/racks/1/picture.svg?face=split&cables=1", cookie)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("GET picture: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename="core-rack-01-split.svg"`; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
	if !strings.HasPrefix(body, "<svg ") || !strings.Contains(body, ">sw-core-24</text>") || !strings.Contains(body, "<circle ") {
		t.Errorf("no rack with cables in the picture: %.300s", body)
	}
	// The demo devices have addresses and serve live data, and none of that is in the file.
	for _, private := range []string{"192.0.2.", "02:00:5e", "demo-", "online"} {
		if strings.Contains(body, private) {
			t.Errorf("the picture has %q in it", private)
		}
	}

	if rec = get("/racks/1/picture.svg?face=nonsense", cookie); !strings.Contains(rec.Header().Get("Content-Disposition"), "-front.svg") || strings.Contains(rec.Body.String(), "<circle ") {
		t.Errorf("without options: %q", rec.Header().Get("Content-Disposition"))
	}
	if rec = get("/racks/999/picture.svg", cookie); rec.Code != http.StatusNotFound {
		t.Errorf("a rack that isn't there: %d", rec.Code)
	}
	if rec = get("/racks/1/picture.svg", nil); rec.Code != http.StatusSeeOther {
		t.Errorf("without signing in: %d", rec.Code)
	}
	if rec = get("/racks/1/settings/inspector?face=rear", cookie); !strings.Contains(rec.Body.String(), `action="/racks/1/picture.svg"`) || !strings.Contains(rec.Body.String(), `<option value="rear" selected>`) {
		t.Error("the rack settings don't offer the picture for the side on screen")
	}
}
