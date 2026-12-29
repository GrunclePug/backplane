package server

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/mcp"
	"github.com/grunclepug/backplane/internal/store"
)

// Every tool of `backplane mcp` must find its request in the API.
func TestMCPToolsReachTheAPI(t *testing.T) {
	e := newAPIEnv(t)
	close(e.hold)
	e.fill(t)
	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()

	ask := func(token, line string) string {
		t.Helper()
		client, err := mcp.NewClient(ts.URL, token)
		if err != nil {
			t.Fatal(err)
		}
		inR, in := io.Pipe()
		out, outW := io.Pipe()
		go func() { _ = outW.CloseWithError(mcp.Serve(t.Context(), inR, outW, client, "test")) }()
		defer func() { _ = in.Close() }()
		answers := bufio.NewReader(out)
		var got string
		for _, line := range []string{`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, line} {
			if _, err := io.WriteString(in, line+"\n"); err != nil {
				t.Fatal(err)
			}
			if got, err = answers.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
		}
		return got
	}

	var listed struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema struct{ Required []string }
			}
		}
	}
	reader := e.token(t, "reader", store.ScopeRead)
	if err := json.Unmarshal([]byte(ask(reader, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)), &listed); err != nil || len(listed.Result.Tools) < 10 {
		t.Fatalf("tools = %+v, %v", listed, err)
	}
	e.waitJob(t, e.token(t, "script", store.ScopePreview), e.startJob(t, e.token(t, "other", store.ScopePreview), "/api/v1/machines/1/preview").ID)
	previewer := e.token(t, "previewer", store.ScopePreview)
	for _, tool := range listed.Result.Tools {
		args := "{}"
		if len(tool.InputSchema.Required) > 0 {
			args = `{"id":1}`
		}
		call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool.Name + `","arguments":` + args + `}}`
		needsPreview := tool.Name == "check_machine" || tool.Name == "preview_machine" || tool.Name == "get_job"
		if got := ask(reader, call); strings.Contains(got, `"isError":true`) != needsPreview || needsPreview && !strings.Contains(got, "reader may only read") {
			t.Errorf("%s with a token that may only read: %s", tool.Name, got)
		}
		// The machine can't be reached, so the check that it asks for has to say so.
		if got := ask(previewer, call); tool.Name == "check_machine" && !strings.Contains(got, "ended as failed: connection refused") || tool.Name != "check_machine" && !strings.Contains(got, `"isError":false`) {
			t.Errorf("%s: %s", tool.Name, got)
		} else if tool.Name == "preview_machine" && !strings.Contains(got, `\"steps\":[{`) {
			t.Errorf("a preview that had already ended comes without its plan: %s", got)
		}
	}
}
