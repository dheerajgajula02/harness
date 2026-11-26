package transport

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Requests must reuse one connection, including when the caller stops reading at [DONE].
func TestHTTPKeepAlive(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", body)
		w.(http.Flusher).Flush() // forces chunked encoding
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	for i := 0; i < 5; i++ {
		resp, err := Do(context.Background(), "POST", srv.URL+"/x", nil,
			func(w io.Writer) error { _, err := io.WriteString(w, fmt.Sprint("req", i)); return err })
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		n, _ := io.ReadAtLeast(resp.Body, buf, len("data: reqN"))
		if !strings.Contains(string(buf[:n]), fmt.Sprint("req", i)) {
			t.Fatalf("bad body %q", buf[:n])
		}
		resp.Body.Close() // without reading [DONE] or the chunked terminator
	}
	if n := conns.Load(); n != 1 {
		t.Fatalf("expected 1 connection, got %d", n)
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
		resp, err := Do(context.Background(), "POST", srvs[k%2].URL, nil, func(w io.Writer) error { return nil })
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
