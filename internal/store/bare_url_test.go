package store

import "testing"

func TestShownTarget(t *testing.T) {
	for _, tc := range []struct{ kind, target, want string }{
		{"http", "https://app.example.test/health", "https://app.example.test"},
		{"http", "app.example.test:8080", "http://app.example.test:8080"},
		{"http", "https://user:pw@app.example.test/a%2Fb?key=k#x", "https://app.example.test"},
		{"http", "user:pw@app.example.test/h?next=https://example.test", "http://app.example.test"},
		{"http", "//user:pw@app.example.test/h", "App"},
		{"http", "http://user:12/34@app.example.test/h", "App"},
		{"http", "http://user:12#34@app.example.test/h", "App"},
		{"http", "http://user:pw@pw@app.example.test/h", "App"},
		{"tcp", "[2001:db8::1]:443", "[2001:db8::1]:443"},
		{"tcp", "https://user:pw@app.example.test", "App"},
		{"icmp", "192.0.2.1", "192.0.2.1"},
		{"icmp", "192.0.2.1#pw", "App"},
	} {
		if got := (Probe{Name: "App", Kind: tc.kind, Target: tc.target}).ShownTarget(); got != tc.want {
			t.Errorf("%s %s: shown as %q, want %q", tc.kind, tc.target, got, tc.want)
		}
	}
}

func TestSafeAddress(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                      "",
		"192.0.2.1:161":                         "192.0.2.1:161",
		"https://pve.example.test:8006/":        "https://pve.example.test:8006/",
		"https://user:pw@nas.example.test":      "https://nas.example.test",
		"user:pw@nas.example.test:9100/m?key=k": "nas.example.test:9100/m",
		"http://user:12/34@nas.example.test":    "",
		"user:12#34@nas.example.test":           "",
		"http://user:pw%40nas.example.test/":    "",
	} {
		if got := SafeAddress(raw); got != want {
			t.Errorf("SafeAddress(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestSafeTarget(t *testing.T) {
	for _, tc := range []struct {
		kind, target, want string
		redacted           bool
	}{
		{"http", "app.example.test:8080/health", "app.example.test:8080/health", false},
		{"http", "https://app.example.test/ä", "https://app.example.test/ä", false},
		{"http", "https://user:pw@app.example.test/health?key=k", "https://app.example.test/health", true},
		{"http", "http://user:pw%40app.example.test/", "App", true},
		{"tcp", "192.0.2.1:22", "192.0.2.1:22", false},
		{"tcp", "192.0.2.1:80/?key=k", "App", true},
	} {
		got, redacted := (Probe{Name: "App", Kind: tc.kind, Target: tc.target}).SafeTarget()
		if got != tc.want || redacted != tc.redacted {
			t.Errorf("%s %s: safe target = %q, %v; want %q, %v", tc.kind, tc.target, got, redacted, tc.want, tc.redacted)
		}
	}
}

func TestLinkWithoutSignIn(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                      "",
		"/racks/1":                              "/racks/1",
		"https://pve.example.test/#v1:0:=a%2Fb": "https://pve.example.test/#v1:0:=a%2Fb",
		"https://nas.example.test/#load=100%":   "https://nas.example.test/#load=100%",
		"https://social.example.test/@name":     "https://social.example.test/@name",
		"https://user:pw@nas.example.test/?a=b#c": "https://nas.example.test/?a=b#c",
		"https://user:12/34@nas.example.test/":    "",
		"https://key/ab==@nas.example.test/":      "",
		"https://user:p%zzw@nas.example.test/":    "",
	} {
		if got := linkWithoutSignIn(raw); got != want {
			t.Errorf("linkWithoutSignIn(%q) = %q, want %q", raw, got, want)
		}
	}
}
