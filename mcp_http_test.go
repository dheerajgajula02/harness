package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHTTPMCP is a Streamable HTTP MCP server: sessions, SSE and JSON replies, a ping to the
// client in the middle of a call, an oversized event, errors, a call that never answers.
type fakeHTTPMCP struct {
	mu       sync.Mutex
	sessions map[string]bool
	inits    int
	deletes  int
	pings    int // ping replies received from the client
	authBad  int
	protoBad int
}

func (f *fakeHTTPMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if r.Header.Get("Authorization") != "Bearer t0ken" {
		f.authBad++
	}
	sid := r.Header.Get("Mcp-Session-Id")
	known := f.sessions[sid]
	f.mu.Unlock()
	if r.Method == "DELETE" {
		f.mu.Lock()
		if known {
			delete(f.sessions, sid)
			f.deletes++
		}
		f.mu.Unlock()
		return
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Params struct {
			Name      string `json:"name"`
			Arguments struct {
				Text string `json:"text"`
			} `json:"arguments"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	if req.Method == "initialize" {
		f.mu.Lock()
		f.inits++
		sid = fmt.Sprintf("sess-%d", f.inits)
		f.sessions[sid] = true
		f.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", sid)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: \nid: 0\nretry: 3000\n\n") // empty priming event, as BrowserOS sends
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"protocolVersion\":%q,\"capabilities\":{}}}\n\n", req.ID, mcpProtocol)
		return
	}
	if !known {
		http.Error(w, "unknown session", 404)
		return
	}
	if r.Header.Get("MCP-Protocol-Version") != mcpProtocol {
		f.mu.Lock()
		f.protoBad++
		f.mu.Unlock()
	}
	if req.Method == "" { // a reply from the client
		if string(req.ID) == `"p1"` && string(req.Result) == "{}" {
			f.mu.Lock()
			f.pings++
			f.mu.Unlock()
		}
		w.WriteHeader(202)
		return
	}
	if len(req.ID) == 0 { // notification
		w.WriteHeader(202)
		return
	}
	text := func(s string) string {
		b, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": s}}})
		return string(b)
	}
	switch req.Method {
	case "tools/list":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"echo","description":"echo","inputSchema":{"type":"object"}},{"name":"big"},{"name":"fail"},{"name":"hang"}]}}`, req.ID)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	switch req.Params.Name {
	case "echo":
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"p1\",\"method\":\"ping\"}\n\n")
		fl.Flush()
		time.Sleep(50 * time.Millisecond) // the client answers the ping on another connection
		// the reply split over two data lines, with CRLF line ends
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\r\ndata: \"result\":%s}\r\n\r\n", req.ID, text("echo: "+req.Params.Arguments.Text))
	case "big":
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%q}\n\n", req.ID, strings.Repeat("x", 9<<20))
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n\n", req.ID, text("after big"))
	case "fail":
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":{\"code\":-32602,\"message\":\"no such page\"}}\n\n", req.ID)
	case "hang":
		fl.Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}
}

func (f *fakeHTTPMCP) get(p *int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *p
}

func httpMCPCfg(t *testing.T, url string, idle int) *Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	cfg := &Config{ConfigDir: filepath.Join(dir, "conf")}
	f := mcpFile{MCPServers: map[string]mcpServerConf{"web": {URL: url, Type: "http", TimeoutSecs: 2, IdleSecs: idle,
		Headers: map[string]string{"Authorization": "Bearer t0ken"}}}}
	if err := writeMCPFile(cfg, f); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopAllMCP)
	return cfg
}

func TestMCPHTTP(t *testing.T) {
	fake := &fakeHTTPMCP{sessions: map[string]bool{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfg := httpMCPCfg(t, srv.URL+"/mcp", 1)

	loadMCP(cfg, quietUI(), "")
	if len(mcpTools) != 4 || mcpTools[0].exposed != "mcp__web__echo" {
		t.Fatalf("discovered %+v (err %q)", mcpTools, mcpServers[0].err)
	}
	s := mcpServers[0]
	if s.running() || fake.get(&fake.deletes) != 1 {
		t.Fatalf("discovery should close its session: running=%v deletes=%d", s.running(), fake.get(&fake.deletes))
	}
	loadMCP(cfg, quietUI(), "")
	if fake.get(&fake.inits) != 1 {
		t.Fatalf("second load should use the cache, inits=%d", fake.get(&fake.inits))
	}
	s = mcpServers[0]

	out, err := dispatchTool(context.Background(), "mcp__web__echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || out != "echo: hi" || !s.running() {
		t.Fatalf("echo: %q %v running=%v", out, err, s.running())
	}
	if fake.get(&fake.pings) != 1 {
		t.Fatalf("the server's ping wasn't answered")
	}
	out, err = dispatchTool(context.Background(), "mcp__web__big", nil)
	if err != nil || out != "after big" {
		t.Fatalf("oversized event should be skipped: %q %v", truncate(out, 80), err)
	}
	if _, err = dispatchTool(context.Background(), "mcp__web__fail", nil); err == nil || !strings.Contains(err.Error(), "no such page") || !s.running() {
		t.Fatalf("a tool error should be reported and keep the session: %v running=%v", err, s.running())
	}
	if fake.get(&fake.inits) != 2 {
		t.Fatalf("calls should share one session, inits=%d", fake.get(&fake.inits))
	}

	fake.mu.Lock() // the server forgets the session (restart): reconnect and send again
	fake.sessions = map[string]bool{}
	fake.mu.Unlock()
	out, err = dispatchTool(context.Background(), "mcp__web__echo", json.RawMessage(`{"text":"again"}`))
	if err != nil || out != "echo: again" || fake.get(&fake.inits) != 3 {
		t.Fatalf("after expiry: %q %v inits=%d", out, err, fake.get(&fake.inits))
	}

	deletes := fake.get(&fake.deletes)
	time.Sleep(1500 * time.Millisecond)
	if s.running() || fake.get(&fake.deletes) != deletes+1 {
		t.Fatalf("idle should close the session: running=%v deletes=%d", s.running(), fake.get(&fake.deletes))
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	if _, err = dispatchTool(ctx, "mcp__web__hang", nil); err != context.Canceled || s.running() || time.Since(start) > 2*time.Second {
		t.Fatalf("cancel: %v running=%v after %s", err, s.running(), time.Since(start))
	}
	start = time.Now()
	if _, err = dispatchTool(context.Background(), "mcp__web__hang", nil); err == nil || !strings.Contains(err.Error(), "timed out") ||
		time.Since(start) > 4*time.Second || s.running() {
		t.Fatalf("timeout: %v after %s running=%v", err, time.Since(start), s.running())
	}
	if fake.get(&fake.authBad) != 0 || fake.get(&fake.protoBad) != 0 {
		t.Fatalf("requests without the configured header: %d, without the protocol version: %d",
			fake.get(&fake.authBad), fake.get(&fake.protoBad))
	}
	out, err = dispatchTool(context.Background(), "mcp__web__echo", json.RawMessage(`{"text":"back"}`))
	if err != nil || out != "echo: back" {
		t.Fatalf("after cancel and timeout: %q %v", out, err)
	}
}

func TestMCPHTTPUnreachable(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	cfg := httpMCPCfg(t, "http://"+addr+"/mcp", 60)
	start := time.Now()
	loadMCP(cfg, quietUI(), "")
	if len(mcpTools) != 0 || mcpServers[0].err == "" || mcpServers[0].running() || time.Since(start) > 3*time.Second {
		t.Fatalf("tools=%d err=%q running=%v after %s", len(mcpTools), mcpServers[0].err, mcpServers[0].running(), time.Since(start))
	}
}

// The model API and a remote MCP server each keep their own kept-alive connection.
func TestHTTPKeepAliveTwoHosts(t *testing.T) {
	var conns [2]atomic.Int32
	var srvs [2]*httptest.Server
	for i := range srvs {
		i := i
		srvs[i] = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			io.WriteString(w, "ok")
		}))
		srvs[i].Config.ConnState = func(c net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns[i].Add(1)
			}
		}
		srvs[i].Start()
		defer srvs[i].Close()
	}
	for k := 0; k < 6; k++ {
		resp, err := doHTTP(context.Background(), "POST", srvs[k%2].URL, nil, func(w io.Writer) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if conns[0].Load() != 1 || conns[1].Load() != 1 {
		t.Fatalf("connections: %d and %d, want 1 each", conns[0].Load(), conns[1].Load())
	}
}

// Tool schemas go into the request as they are: they must be compact, valid JSON.
func TestRequestToolSchemas(t *testing.T) {
	indented := json.RawMessage("{\n  \"type\": \"object\",\n  \"properties\": {\"url\": {\"type\": \"string\"}}\n}")
	schemas := []json.RawMessage{tools[0].Schema, toolSchema("mcp__x__open", "opens \"a\" page\n", compactSchema(indented)),
		toolSchema("mcp__x__bad", "", compactSchema(json.RawMessage(`[1,`))), toolSchema("mcp__x__none", "", compactSchema(nil))}
	var b strings.Builder
	if err := writeRequest(&b, &chatRequest{Model: "m", Tools: schemas, Stream: true,
		Messages: []Message{{Role: "user", Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Model    string            `json:"model"`
		Tools    []json.RawMessage `json:"tools"`
		Messages []Message         `json:"messages"`
	}
	if err := json.Unmarshal([]byte(b.String()), &got); err != nil {
		t.Fatalf("request isn't valid JSON: %v\n%s", err, b.String())
	}
	if len(got.Tools) != 4 || got.Model != "m" || len(got.Messages) != 1 {
		t.Fatalf("got %+v", got)
	}
	want := `{"type":"function","function":{"name":"mcp__x__open","description":"opens \"a\" page\n","parameters":{"type":"object","properties":{"url":{"type":"string"}}}}}`
	if string(got.Tools[1]) != want {
		t.Fatalf("schema\n got %s\nwant %s", got.Tools[1], want)
	}
	for _, i := range []int{2, 3} {
		if !strings.Contains(string(got.Tools[i]), `"parameters":{"type":"object","properties":{}}`) {
			t.Fatalf("missing or bad schema should become an empty object: %s", got.Tools[i])
		}
	}
	if strings.Contains(b.String(), "\n  ") {
		t.Fatal("indentation from the server's schema was sent")
	}
}
