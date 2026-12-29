package mcpgw

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/imohiyoko/agent/internal/audit"
	"github.com/imohiyoko/agent/internal/sandbox"
	"github.com/imohiyoko/agent/internal/spec"
)

// TestMain lets the test binary act as a fake stdio MCP server.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_MCP") == "1" {
		fakeServer()
		return
	}
	os.Exit(m.Run())
}

func fakeServer() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var m map[string]json.RawMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		id, ok := m["id"]
		if !ok {
			continue
		}
		var method string
		_ = json.Unmarshal(m["method"], &method)
		var result string
		switch method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"0"}}`
		case "tools/list":
			result = `{"tools":[{"name":"read_file","inputSchema":{}},{"name":"delete_file","inputSchema":{}}]}`
		case "tools/call":
			result = `{"content":[{"type":"text","text":"called"}]}`
		default:
			result = `{}`
		}
		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, result)
	}
}

func setup(t *testing.T) *httptest.Server {
	ns := &spec.Namespace{Name: "t", MCP: spec.MCP{Servers: []spec.MCPServer{{Name: "fake", Command: []string{"x"}, Tools: []string{"read_file"}}}}}
	g := New(ns, func(s *spec.MCPServer) (*sandbox.Cmd, error) {
		c := exec.Command(os.Args[0])
		c.Env = append(os.Environ(), "FAKE_MCP=1")
		return &sandbox.Cmd{Cmd: c}, nil
	}, audit.New(t.TempDir()))
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, url, session, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(bytes.TrimSpace(b), &m)
	return resp, m
}

func TestGatewayFiltersTools(t *testing.T) {
	srv := setup(t)
	url := srv.URL + "/mcp/fake"
	resp, m := post(t, url, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	sid := resp.Header.Get("Mcp-Session-Id")
	if sid == "" || m["result"] == nil {
		t.Fatalf("initialize: %v %v", resp.Status, m)
	}
	if r, _ := post(t, url, sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); r.StatusCode != 202 {
		t.Fatalf("notification: %s", r.Status)
	}

	_, m = post(t, url, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := m["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "read_file" {
		t.Fatalf("tools/list not filtered: %v", tools)
	}

	_, m = post(t, url, sid, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_file"}}`)
	if m["result"] == nil {
		t.Fatalf("allowed call failed: %v", m)
	}
	_, m = post(t, url, sid, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"delete_file"}}`)
	if m["error"] == nil {
		t.Fatalf("denied tool was called: %v", m)
	}
	// Keys that differ only in case must not let a checked method or tool
	// name differ from the one the server reads.
	for _, b := range []string{
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","Method":"ping","params":{"name":"delete_file"}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"delete_file","Name":"read_file"}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"delete_file"},"paramſ":{"name":"read_file"}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"Name":"read_file"}}`,
	} {
		if _, m = post(t, url, sid, b); m["error"] == nil {
			t.Fatalf("ambiguous message was accepted: %s -> %v", b, m)
		}
	}
	_, m = post(t, url, sid, `{"jsonrpc":"2.0","id":5,"method":"resources/list"}`)
	if m["error"] == nil {
		t.Fatalf("resources must be denied by default: %v", m)
	}
}

func TestGatewayRejectsUnknownServerAndSession(t *testing.T) {
	srv := setup(t)
	if r, _ := post(t, srv.URL+"/mcp/other", "", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`); r.StatusCode != 404 {
		t.Errorf("unknown server: %s", r.Status)
	}
	if r, _ := post(t, srv.URL+"/mcp/fake", "made-up", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); r.StatusCode != 404 {
		t.Errorf("unknown session: %s", r.Status)
	}
	if r, _ := post(t, srv.URL+"/mcp/fake", "", `[{"jsonrpc":"2.0","id":1,"method":"initialize"}]`); r.StatusCode != 200 {
		t.Errorf("batch: %s", r.Status)
	}
}

func TestConfigJSON(t *testing.T) {
	ns := &spec.Namespace{MCP: spec.MCP{Servers: []spec.MCPServer{{Name: "files"}}}}
	b, _ := ConfigJSON(ns, "127.0.0.1:3129")
	if !strings.Contains(string(b), `"url": "http://127.0.0.1:3129/mcp/files"`) {
		t.Fatal(string(b))
	}
}

func TestDecodeStrict(t *testing.T) {
	for _, b := range []string{`{"a":1,"a":2}`, `{"x":{"k":1,"K":2}}`, `[{"a":1,"A":1}]`, `{"a":1} {}`,
		"{\"params\":1,\"paramſ\":2}", `{"params":1,"param\u017f":2}`, "{\"k\":1,\"K\":2}", `null`} {
		var m message
		if decodeStrict([]byte(b), &m) == nil {
			t.Errorf("%s must be rejected", b)
		}
	}
	var m message
	if err := decodeStrict([]byte(`{"jsonrpc":"2.0","id":1,"method":"x","params":{"a":[{"b":1},{"b":2}]}}`), &m); err != nil {
		t.Errorf("valid message rejected: %v", err)
	}
}

// A key that only looks like a field name is not read as that field.
func TestDecodeStrictExactNames(t *testing.T) {
	var m message
	if err := decodeStrict([]byte(`{"jsonrpc":"2.0","id":1,"Method":"ping","param\u017f":{},"extra":1}`), &m); err != nil {
		t.Fatal(err)
	}
	if m.Method != "" || m.Params != nil || string(m.ID) != "1" {
		t.Fatalf("read inexact names: %+v", m)
	}
}

// foldKey must agree with encoding/json about which keys are the same field.
// U+3000 is past every rune that folds to an ASCII letter (the last is U+212A).
func TestFoldKeyMatchesEncodingJSON(t *testing.T) {
	for r := rune(1); r < 0x3000; r++ {
		if r == '"' || r == '\\' || r < 0x20 {
			continue
		}
		var v struct {
			Params int `json:"params"`
			K      int `json:"k"`
		}
		for _, name := range []string{"param" + string(r), string(r)} {
			v.Params, v.K = 0, 0
			if err := json.Unmarshal([]byte(`{"`+name+`":1}`), &v); err != nil {
				t.Fatal(err)
			}
			got := foldKey(name) == foldKey("params") || foldKey(name) == foldKey("k")
			if want := v.Params+v.K > 0; got != want {
				t.Fatalf("%q: foldKey says same field = %v, encoding/json says %v", name, got, want)
			}
		}
	}
}

func TestRelaySSEMultiLineAndCap(t *testing.T) {
	g := New(&spec.Namespace{Name: "t"}, nil, audit.New(t.TempDir()))
	srv := &spec.MCPServer{Name: "r", Tools: []string{"read_file"}}
	in := "id: 1\ndata: {\"jsonrpc\":\"2.0\",\ndata: \"id\":1,\"result\":{}}\n\n"
	rec := httptest.NewRecorder()
	g.relaySSE(rec, strings.NewReader(in), srv, false)
	// The message is written again on one line.
	want := "id: 1\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n"
	if rec.Body.String() != want {
		t.Fatalf("got %q, want %q", rec.Body.String(), want)
	}

	big := strings.Repeat("data: "+strings.Repeat("x", 1<<20)+"\n", 20) + "\n"
	rec = httptest.NewRecorder()
	g.relaySSE(rec, strings.NewReader(big), srv, false)
	if rec.Body.Len() != 0 {
		t.Fatalf("an event over the cap must not be relayed (%d bytes out)", rec.Body.Len())
	}
}

// A server that is a wrapper: closing the session also ends what it started.
func TestCloseEndsTheWholeServer(t *testing.T) {
	ns := &spec.Namespace{Name: "t"}
	out := t.TempDir() + "/pid"
	g := New(ns, func(*spec.MCPServer) (*sandbox.Cmd, error) {
		return &sandbox.Cmd{Cmd: exec.Command("sh", "-c", "sleep 60 & echo $! > "+out+"; wait")}, nil
	}, audit.New(t.TempDir()))
	s, err := g.open(&spec.MCPServer{Name: "s"})
	if err != nil {
		t.Fatal(err)
	}
	pid := 0
	for i := 0; i < 100 && pid == 0; i++ {
		time.Sleep(50 * time.Millisecond)
		b, _ := os.ReadFile(out)
		fmt.Sscan(string(b), &pid)
	}
	if pid == 0 {
		t.Fatal("the server did not start")
	}
	g.drop(s)
	for i := 0; i < 100; i++ {
		st, _ := exec.Command("ps", "-o", "stat=", "-p", fmt.Sprint(pid)).Output()
		if f := strings.TrimSpace(string(st)); f == "" || strings.HasPrefix(f, "Z") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Error("the server's child is still running")
}

func TestFilterMessageFailsClosed(t *testing.T) {
	g := New(&spec.Namespace{Name: "t"}, nil, audit.New(t.TempDir()))
	srv := &spec.MCPServer{Name: "r", Tools: []string{"read_file"}}
	tools := `{"tools":[{"name":"read_file"},{"name":"delete_file"}]}`
	for _, in := range []string{
		`[{"jsonrpc":"2.0","id":1,"result":` + tools + `}]`,
		`[{"jsonrpc":"2.0","id":9,"method":"sampling/createMessage"}]`,
		`{"jsonrpc":"2.0","id":1,"result":` + tools + `}{}`,
		`"text"`, `null`, `delete_file`,
		`{"jsonrpc":"2.0","id":9,"method":"sampling/createMessage"}`,
	} {
		if out := g.filterMessage([]byte(in), srv, true); out != nil {
			t.Errorf("%s passed as %s", in, out)
		}
	}
	for _, in := range []string{
		`{"jsonrpc":"2.0","id":1,"result":` + tools + `}`,
		`{"jsonrpc":"2.0","id":1,"result":` + tools + `,"Result":{}}`,
		`{"jsonrpc":"2.0","id":1,"Result":{},"result":` + tools + `}`,
		`{"jsonrpc":"2.0","method":"notifications/x","result":` + tools + `}`,
	} {
		out := string(g.filterMessage([]byte(in), srv, true))
		if !strings.Contains(out, "read_file") || strings.Contains(out, "delete_file") || strings.Contains(out, "Result") {
			t.Errorf("%s became %s", in, out)
		}
	}
	for _, in := range []string{
		`{"jsonrpc":"2.0","id":1,"result":null}`,
		`{"jsonrpc":"2.0","method":"notifications/x","result":null}`,
	} {
		if out := string(g.filterMessage([]byte(in), srv, true)); !strings.Contains(out, `"tools":[]`) {
			t.Errorf("%s became %s", in, out)
		}
	}
	// An answer to another request passes, with keys that differ only in case.
	in := `{"jsonrpc":"2.0","id":1,"result":{"a":1,"A":2}}`
	if out := string(g.filterMessage([]byte(in), srv, false)); out != in {
		t.Errorf("got %s", out)
	}
	if out := string(g.filterMessage([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":1}}`), srv, false)); !strings.Contains(out, `"id":null`) {
		t.Errorf("got %s", out)
	}
}

func TestRelaySSEHiddenData(t *testing.T) {
	g := New(&spec.Namespace{Name: "t"}, nil, audit.New(t.TempDir()))
	srv := &spec.MCPServer{Name: "r", Tools: []string{"read_file"}}
	msg := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"read_file"},{"name":"delete_file"}]}}`
	for _, in := range []string{
		"\ufeffdata: " + msg + "\n\n",
		": x\rdata: " + msg + "\r\r",
		"id: 1\rdata: " + msg + "\n\n",
		"data: " + msg + "\r\n\r\n",
		"data: [" + msg + "]\n\ndata: " + msg + "\n\n",
	} {
		rec := httptest.NewRecorder()
		g.relaySSE(rec, strings.NewReader(in), srv, true)
		if out := rec.Body.String(); strings.Contains(out, "delete_file") || strings.Count(out, "read_file") != 1 {
			t.Errorf("%q became %q", in, out)
		}
	}
	// An event with an id and no message yet, and a keep-alive comment.
	in := "id: 7\ndata:\n\n: ping\n\n"
	rec := httptest.NewRecorder()
	g.relaySSE(rec, strings.NewReader(in), srv, true)
	if rec.Body.String() != in {
		t.Errorf("got %q, want %q", rec.Body.String(), in)
	}
}

func TestRemoteAnswerOfAnotherType(t *testing.T) {
	tools := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"read_file"},{"name":"delete_file"}]}}`
	var ct, body string
	code := 200
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	defer up.Close()
	ns := &spec.Namespace{Name: "t", MCP: spec.MCP{Servers: []spec.MCPServer{{Name: "r", Credential: "c", Path: "/mcp", Tools: []string{"read_file"}}}}}
	g := New(ns, nil, audit.New(t.TempDir()))
	pu, _ := url.Parse(up.URL)
	g.SetRemote(&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}, "k")
	call := func() (int, string) {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp/r", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
		return rec.Code, rec.Body.String()
	}
	ct, body = "text/plain", `{"jsonrpc":"2.0","id":1,"result":null}`
	if _, out := call(); !strings.Contains(out, `"tools":[]`) {
		t.Errorf("null result: %s", out)
	}
	ct, body = "text/event-stream", "data: "+body+"\n\n"
	if _, out := call(); !strings.HasPrefix(out, "data: ") || !strings.Contains(out, `"tools":[]`) {
		t.Errorf("null result as an event: %s", out)
	}
	for _, ct = range []string{"application/json", "Application/JSON; charset=utf-8", "text/plain", "TEXT/Event-Stream", ""} {
		body = tools
		if strings.EqualFold(ct, "text/event-stream") {
			body = "data: " + tools + "\n\n"
		}
		if _, out := call(); !strings.Contains(out, "read_file") || strings.Contains(out, "delete_file") {
			t.Errorf("%q: %s", ct, out)
		}
	}
	ct, body = "application/json", "["+tools+"]"
	if _, out := call(); !strings.Contains(out, "dropped") || strings.Contains(out, "delete_file") {
		t.Errorf("batch: %s", out)
	}
	code, body = 202, ""
	if c, out := call(); c != 202 || out != "" {
		t.Errorf("empty 202: %d %q", c, out)
	}
	code, body = 401, `{"error":"no"}`
	if c, out := call(); c != 401 || out != body {
		t.Errorf("error page: %d %q", c, out)
	}
}

func TestSessionLimit(t *testing.T) {
	ns := &spec.Namespace{Name: "t", MCP: spec.MCP{Servers: []spec.MCPServer{{Name: "s", Command: []string{"cat"}, Tools: []string{"x"}}}}}
	started := 0
	g := New(ns, func(*spec.MCPServer) (*sandbox.Cmd, error) {
		started++
		return &sandbox.Cmd{Cmd: exec.Command("cat")}, nil
	}, audit.New(t.TempDir()))
	srv := ns.MCPServer("s")
	var all []*session
	for i := 0; i < maxSessions; i++ {
		s, err := g.open(srv)
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		all = append(all, s)
	}
	if _, err := g.open(srv); !errors.Is(err, errTooMany) || started != maxSessions {
		t.Fatalf("over the limit: %v, %d started", err, started)
	}
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp/s", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)))
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status %d", rec.Code)
	}
	// The session unused for longest makes room, but not one with a request
	// in progress.
	old := time.Now().Add(-2 * evictAfter).UnixNano()
	all[3].last.Store(old - 1)
	all[3].mu.Lock()
	all[3].wait["1"] = make(chan message, 1)
	all[3].mu.Unlock()
	all[5].last.Store(old)
	// Looking a session up for a request counts as use at once.
	all[7].last.Store(old - 1)
	req := httptest.NewRequest("POST", "/mcp/s", nil)
	req.Header.Set("Mcp-Session-Id", all[7].id)
	if g.session(req, "s") != all[7] {
		t.Fatal("session not found")
	}
	s, err := g.open(srv)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.sessions) != maxSessions || g.sessions[all[3].id] == nil || g.sessions[all[7].id] == nil || g.sessions[all[5].id] != nil {
		t.Errorf("the wrong session was closed (%d left)", len(g.sessions))
	}
}

// A session found for a request must not be closed to make room for another,
// even when both happen at once.
func TestSessionLookupDuringEviction(t *testing.T) {
	ns := &spec.Namespace{Name: "t", MCP: spec.MCP{Servers: []spec.MCPServer{{Name: "s", Command: []string{"cat"}, Tools: []string{"x"}}}}}
	g := New(ns, func(*spec.MCPServer) (*sandbox.Cmd, error) { return &sandbox.Cmd{Cmd: exec.Command("cat")}, nil }, audit.New(t.TempDir()))
	srv := ns.MCPServer("s")
	var all []*session
	for i := 0; i < maxSessions; i++ {
		s, err := g.open(srv)
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		all = append(all, s)
	}
	old := time.Now().Add(-2 * evictAfter).UnixNano()
	for _, s := range all {
		s.last.Store(old)
	}
	found := make([]bool, len(all))
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i, s := range all {
		wg.Add(2)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", "/mcp/s", nil)
			req.Header.Set("Mcp-Session-Id", s.id)
			<-begin
			found[i] = g.session(req, "s") != nil
		}()
		go func() {
			defer wg.Done()
			<-begin
			if s, err := g.open(srv); err == nil {
				t.Cleanup(s.close)
			} else if !errors.Is(err, errTooMany) {
				t.Error(err)
			}
		}()
	}
	close(begin)
	wg.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, s := range all {
		if found[i] && g.sessions[s.id] == nil {
			t.Errorf("session %d was closed after a request found it", i)
		}
	}
}

// A server that is still starting when the namespace stops is stopped too.
func TestStopWhileStarting(t *testing.T) {
	ns := &spec.Namespace{Name: "t", MCP: spec.MCP{Servers: []spec.MCPServer{{Name: "s", Command: []string{"cat"}}}}}
	ctx, cancel := context.WithCancel(context.Background())
	reaped := make(chan struct{})
	cmd := exec.Command("sleep", "60")
	g := New(ns, func(*spec.MCPServer) (*sandbox.Cmd, error) {
		cancel()
		<-reaped
		return &sandbox.Cmd{Cmd: cmd}, nil
	}, audit.New(t.TempDir()))
	go func() { g.Reap(ctx); close(reaped) }()
	if s, err := g.open(ns.MCPServer("s")); err == nil {
		s.close()
		t.Fatal("a session was opened after the end")
	}
	g.mu.Lock()
	if len(g.sessions) != 0 || g.opening != 0 {
		t.Errorf("%d sessions, %d opening", len(g.sessions), g.opening)
	}
	g.mu.Unlock()
	for i := 0; syscall.Kill(cmd.Process.Pid, 0) == nil; i++ {
		if i == 100 {
			t.Fatal("the server is still running")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
