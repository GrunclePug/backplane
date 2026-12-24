package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunMCP(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"path":"`+r.URL.Path+`"}`)
	}))
	defer api.Close()
	const call = `{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_racks"}}`

	for _, tc := range []struct {
		name, address, token string
		args                 []string
		code                 int
		out, err             string
	}{
		{"from the environment", api.URL, "bp_x", nil, 0, `/api/v1/racks`, ""},
		{"the flag wins", "http://192.0.2.1", "bp_x", []string{"--url", api.URL}, 0, `/api/v1/racks`, ""},
		{"no address", "", "bp_x", nil, 2, "", "BACKPLANE_URL"},
		{"no token", api.URL, "", nil, 1, "", "an API token is missing"},
		{"unknown flag", api.URL, "bp_x", []string{"--token", "bp_x"}, 2, "", "not defined"},
		{"argument", api.URL, "bp_x", []string{"serve"}, 2, "", `unexpected argument "serve"`},
		{"help", "", "", []string{"--help"}, 0, "", "Usage: BACKPLANE_TOKEN="},
	} {
		t.Setenv("BACKPLANE_URL", tc.address)
		t.Setenv("BACKPLANE_TOKEN", tc.token)
		var stdout, stderr bytes.Buffer
		code := runMCP(tc.args, strings.NewReader(call), &stdout, &stderr)
		if code != tc.code || !strings.Contains(stdout.String(), tc.out) || !strings.Contains(stderr.String(), tc.err) || (tc.err == "") != (stderr.Len() == 0) || (tc.out == "") != (stdout.Len() == 0) {
			t.Errorf("%s: exit %d\nstdout: %s\nstderr: %s", tc.name, code, stdout.String(), stderr.String())
		}
	}
}
