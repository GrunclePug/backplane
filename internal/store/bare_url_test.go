package store

import "testing"

func TestShownTarget(t *testing.T) {
	for _, tc := range []struct{ kind, target, want string }{
		{"http", "https://app.example.test/health", "https://app.example.test/health"},
		{"http", "app.example.test:8080", "http://app.example.test:8080"},
		{"http", "https://user:pw@app.example.test/a%2Fb?key=k#x", "https://app.example.test/a%2Fb"},
		{"http", "user:pw@app.example.test/h?next=https://example.test", "http://app.example.test/h"},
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
