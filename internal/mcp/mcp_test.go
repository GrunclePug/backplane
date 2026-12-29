package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

// session is a client that writes messages by hand.
type session struct {
	t     *testing.T
	in    *io.PipeWriter
	lines chan string
	done  chan error
}

// start serves an API that api answers for.
func start(t *testing.T, api http.HandlerFunc) *session {
	t.Helper()
	ts := httptest.NewServer(api)
	t.Cleanup(ts.Close)
	client, err := NewClient(ts.URL+"/", "bp_test")
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &session{t: t, in: inW, lines: make(chan string, 100), done: make(chan error, 1)}
	srv := newServer(outW, client, "1.2.3")
	srv.jobPoll, srv.jobWait = 5*time.Millisecond, 200*time.Millisecond
	go func() {
		s.done <- srv.serve(t.Context(), inR)
		_ = outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, maxAnswer)
		for sc.Scan() {
			s.lines <- sc.Text()
		}
		close(s.lines)
	}()
	t.Cleanup(func() { _ = inW.Close() })
	return s
}

func (s *session) send(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatal(err)
	}
}

type answer struct {
	ID     json.RawMessage `json:"id"`
	Result map[string]any  `json:"result"`
	Error  *rpcError       `json:"error"`
}

func (a answer) text() string {
	content, _ := a.Result["content"].([]any)
	if len(content) != 1 {
		return fmt.Sprintf("no text in %+v", a)
	}
	return content[0].(map[string]any)["text"].(string)
}

func (s *session) read() answer {
	s.t.Helper()
	select {
	case line, ok := <-s.lines:
		var a answer
		if err := json.Unmarshal([]byte(line), &a); !ok || err != nil {
			s.t.Fatalf("answer %q: %v", line, err)
		}
		return a
	case <-time.After(10 * time.Second):
		s.t.Fatal("no answer")
		return answer{}
	}
}

func (s *session) ask(line string) answer {
	s.t.Helper()
	s.send(line)
	return s.read()
}

func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func TestClientWithoutHandshake(t *testing.T) {
	s := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/v1/racks/7" || r.Header.Get("Authorization") != "Bearer bp_test" {
			t.Errorf("request %s %s with %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		reply(w, 200, "{\"id\":7,\"name\":\"Hall\"}\n")
	})
	a := s.ask(`{"jsonrpc":"2.0","id":"d","method":"server/discover","params":{` + modernMeta + `}}`)
	if a.Error != nil || string(a.ID) != `"d"` || a.Result["resultType"] != "complete" || fmt.Sprint(a.Result["supportedVersions"]) != "[2026-07-28]" || a.Result["ttlMs"] != 3600000.0 || a.Result["cacheScope"] != "public" {
		t.Errorf("server/discover = %+v", a)
	}
	if info := a.Result["_meta"].(map[string]any)[metaServer].(map[string]any); info["name"] != "backplane" || info["version"] != "1.2.3" {
		t.Errorf("server info = %v", info)
	}
	a = s.ask(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{` + modernMeta + `}}`)
	if got := len(a.Result["tools"].([]any)); a.Error != nil || got != len(tools) || a.Result["ttlMs"] != 3600000.0 || a.Result["resultType"] != "complete" {
		t.Errorf("tools/list = %+v", a)
	}
	a = s.ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_rack","arguments":{"id":7},` + modernMeta + `}}`)
	if a.text() != `{"id":7,"name":"Hall"}` || a.Result["isError"] != false || a.Result["resultType"] != "complete" {
		t.Errorf("tools/call = %+v", a)
	}
}

func TestClientWithHandshake(t *testing.T) {
	s := start(t, func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, `{"items":[]}`) })
	// It may try the new protocol first.
	if a := s.ask(`{"jsonrpc":"2.0","id":0,"method":"tools/list"}`); a.Error == nil || a.Error.Code != codeInvalidParams {
		t.Errorf("tools/list before initialize = %+v", a)
	}
	for asked, want := range map[string]string{"2025-06-18": "2025-06-18", "2025-11-25": "2025-11-25", "2024-11-05": "2025-11-25", "2030-01-01": "2025-11-25"} {
		a := s.ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + asked + `","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`)
		if a.Error != nil || a.Result["protocolVersion"] != want || a.Result["serverInfo"] == nil || a.Result["instructions"] == "" {
			t.Errorf("initialize with %s = %+v", asked, a)
		}
	}
	s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if a := s.ask(`{"jsonrpc":"2.0","id":2,"method":"ping"}`); a.Error != nil || string(a.ID) != "2" || len(a.Result) != 0 {
		t.Errorf("ping = %+v", a)
	}
	if a := s.ask(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`); a.Error != nil || len(a.Result) != 1 {
		t.Errorf("tools/list = %+v", a)
	}
	if a := s.ask(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_racks","_meta":{"progressToken":1}}}`); a.text() != `{"items":[]}` || a.Result["resultType"] != nil {
		t.Errorf("tools/call = %+v", a)
	}
}

func TestWrongMessages(t *testing.T) {
	s := start(t, func(http.ResponseWriter, *http.Request) { t.Error("a wrong message reached the API") })
	call := func(name, args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `,` + modernMeta + `}}`
	}
	for _, tc := range []struct {
		name, line string
		code       int
		id         string
	}{
		{"no JSON", `{"jsonrpc":`, codeParse, ""},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, codeInvalidRequest, ""},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, codeInvalidRequest, ""},
		{"object id", `{"jsonrpc":"2.0","id":{},"method":"ping"}`, codeInvalidRequest, ""},
		{"wrong version of JSON-RPC", `{"jsonrpc":2,"id":1,"method":"ping"}`, codeInvalidRequest, "1"},
		{"no version of JSON-RPC", `{"id":1,"method":"ping"}`, codeInvalidRequest, "1"},
		{"an answer", `{"jsonrpc":"2.0","id":1,"result":{}}`, codeInvalidRequest, ""},
		{"too long", `{"jsonrpc":"2.0","id":1,"method":"` + strings.Repeat("x", maxMessage) + `"}`, codeParse, ""},
		{"params that are a list", `{"jsonrpc":"2.0","id":1,"method":"ping","params":[1]}`, codeInvalidParams, "1"},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{` + modernMeta + `}}`, codeUnknownMethod, "1"},
		{"unknown protocol", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"1900-01-01"}}}`, codeUnsupportedVersion, "1"},
		{"no capabilities", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`, codeInvalidParams, "1"},
		{"no protocol", `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, codeInvalidParams, "1"},
		{"unknown tool", call("delete_rack", `{}`), codeInvalidParams, "1"},
	} {
		if a := s.ask(tc.line); a.Error == nil || a.Error.Code != tc.code || string(a.ID) != tc.id {
			t.Errorf("%s: %+v, want error %d for id %s", tc.name, a, tc.code, tc.id)
		}
	}
	if a := s.ask(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"1900-01-01"}}}`); fmt.Sprint(a.Error.Data) != "map[requested:1900-01-01 supported:[2026-07-28]]" {
		t.Errorf("unsupported version names %v", a.Error.Data)
	}
	for _, args := range []string{`{}`, `{"id":0}`, `{"id":-1}`, `{"id":"7/../../8"}`, `{"id":1.5}`, `{"id":1,"force":true}`, `[1]`, `null`} {
		if a := s.ask(call("get_rack", args)); a.Error != nil || a.Result["isError"] != true {
			t.Errorf("get_rack with %s = %+v", args, a)
		}
	}
	if a := s.ask(call("list_racks", `{"id":1}`)); a.Result["isError"] != true {
		t.Errorf("list_racks with an id = %+v", a)
	}
}

func TestAPIFailures(t *testing.T) {
	var answer atomic.Value
	s := start(t, func(w http.ResponseWriter, r *http.Request) { answer.Load().(http.HandlerFunc)(w, r) })
	for _, tc := range []struct {
		want string
		api  http.HandlerFunc
	}{
		{"this API token is unknown, revoked or expired", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, 401, `{"error":"this API token is unknown, revoked or expired"}`)
		}},
		{"is it a Backplane with an API?", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }},
		{"redirects to another address", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.invalid/", http.StatusFound)
		}},
		{"HTTP 502", func(w http.ResponseWriter, _ *http.Request) { reply(w, 502, `{}`) }},
		{"can't reach Backplane", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
	} {
		answer.Store(tc.api)
		a := s.ask(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_racks",` + modernMeta + `}}`)
		if a.Result["isError"] != true || !strings.Contains(a.text(), tc.want) || strings.Contains(a.text(), "bp_test") {
			t.Errorf("answer = %q, want %q", a.text(), tc.want)
		}
	}
}

func TestJobs(t *testing.T) {
	var polls atomic.Int32
	job := func(status, finished string) string {
		return `{"id":5,"status":"` + status + `","error":"","finished_at":` + finished + `}`
	}
	s := start(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/machines/1/check", "POST /api/v1/machines/1/preview", "POST /api/v1/machines/2/check", "POST /api/v1/machines/3/preview":
			polls.Store(0)
			body := job("queued", "null")
			if strings.Contains(r.URL.Path, "/2/") {
				body = strings.Replace(body, `"id":5`, `"id":6`, 1)
			} else if strings.Contains(r.URL.Path, "/3/") {
				body = strings.Replace(body, `"id":5`, `"id":7`, 1)
			}
			reply(w, 202, body)
		case "GET /api/v1/jobs/5":
			if polls.Add(1) < 3 {
				reply(w, 200, job("running", "null"))
				return
			}
			reply(w, 200, job("succeeded", `"2026-01-01T00:00:00Z"`))
		case "GET /api/v1/jobs/6":
			reply(w, 200, `{"id":6,"status":"failed","error":"connection refused","finished_at":"2026-01-01T00:00:00Z"}`)
		case "GET /api/v1/jobs/7":
			reply(w, 200, `{"id":7,"status":"running","finished_at":null}`)
		case "GET /api/v1/machines/1":
			reply(w, 200, `{"id":1,"state":"clean"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	for _, tc := range []struct {
		tool, id, want string
		isError        bool
	}{
		{"check_machine", "1", `{"id":1,"state":"clean"}`, false},
		{"preview_machine", "1", job("succeeded", `"2026-01-01T00:00:00Z"`), false},
		{"check_machine", "2", "job 6 ended as failed: connection refused", true},
		{"preview_machine", "3", "Job 7 is still running. Look at it with get_job later.", false},
	} {
		a := s.ask(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tc.tool + `","arguments":{"id":` + tc.id + `},` + modernMeta + `}}`)
		if a.text() != tc.want || a.Result["isError"] != tc.isError {
			t.Errorf("%s %s = %q, error %v", tc.tool, tc.id, a.text(), a.Result["isError"])
		}
	}
}

func TestCancelAndEnd(t *testing.T) {
	asked, gone := make(chan bool, 1), make(chan bool, 1)
	s := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/racks" {
			asked <- true
			<-r.Context().Done()
			gone <- true
			return
		}
		time.Sleep(20 * time.Millisecond)
		reply(w, 200, `{"items":[]}`)
	})
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_racks",` + modernMeta + `}}`)
	<-asked
	if a := s.ask(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_probes",` + modernMeta + `}}`); a.Error == nil {
		t.Errorf("a second request with the same id = %+v", a)
	}
	s.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	<-gone
	// The cancelled call gets no answer; one that is under way when the input ends still does.
	s.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_probes",` + modernMeta + `}}`)
	_ = s.in.Close()
	if a := s.read(); string(a.ID) != "2" || a.text() != `{"items":[]}` {
		t.Errorf("last answer = %+v", a)
	}
	if err := <-s.done; err != nil {
		t.Errorf("end = %v", err)
	}
	if line, ok := <-s.lines; ok {
		t.Errorf("unexpected message %s", line)
	}
}

func TestWaitingForJobsLeavesRoom(t *testing.T) {
	s := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/racks" {
			reply(w, 200, `{"items":[]}`)
			return
		}
		reply(w, 202, `{"id":5,"status":"running","finished_at":null}`)
	})
	for i := range 2 * maxRequests {
		s.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"check_machine","arguments":{"id":1},%s}}`, i, modernMeta))
	}
	if a := s.ask(`{"jsonrpc":"2.0","id":"racks","method":"tools/call","params":{"name":"list_racks",` + modernMeta + `}}`); string(a.ID) != `"racks"` {
		t.Errorf("the first answer is for %s", a.ID)
	}
}

// A client may use an id again once it has cancelled the call that had it.
func TestReuseOfACancelledID(t *testing.T) {
	asked, release := make(chan bool, 1), make(chan bool)
	s := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/racks" {
			asked <- true
			<-r.Context().Done()
			return
		}
		<-release
		reply(w, 200, `{"items":["new"]}`)
	})
	call := func(tool string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `",` + modernMeta + `}}`
	}
	s.send(call("list_racks"))
	<-asked
	s.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	s.send(call("list_probes"))
	time.Sleep(50 * time.Millisecond) // for the cancelled call to end
	close(release)
	if a := s.read(); a.text() != `{"items":["new"]}` || a.Result["isError"] != false {
		t.Errorf("answer = %+v", a)
	}
	_ = s.in.Close()
	if err := <-s.done; err != nil {
		t.Errorf("end = %v", err)
	}
	if line, ok := <-s.lines; ok {
		t.Errorf("unexpected message %s", line)
	}
}

func TestEndDoesNotWaitForSlowCalls(t *testing.T) {
	asked := make(chan bool, 1)
	s := start(t, func(_ http.ResponseWriter, r *http.Request) {
		asked <- true
		<-r.Context().Done()
	})
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_racks",` + modernMeta + `}}`)
	<-asked
	begin := time.Now()
	_ = s.in.Close()
	if err := <-s.done; err != nil || time.Since(begin) > 3*finishWithin {
		t.Errorf("ended after %s with %v", time.Since(begin), err)
	}
}

func TestNewClient(t *testing.T) {
	for _, address := range []string{"", "backplane.example", "ftp://backplane.example", "https://", "https://user:pw@backplane.example", "https://backplane.example/?a=1", "http://[::1"} {
		if _, err := NewClient(address, "bp_test"); err == nil || strings.Contains(err.Error(), "pw") {
			t.Errorf("NewClient(%q) = %v, want a refusal", address, err)
		}
	}
	if _, err := NewClient("https://backplane.example", " "); err == nil {
		t.Error("NewClient without a token must fail")
	}
	c, err := NewClient(" https://backplane.example/ ", "bp_test\n")
	if err != nil || c.base != "https://backplane.example/api/v1" || c.token != "bp_test" {
		t.Errorf("client = %+v, %v", c, err)
	}
}
