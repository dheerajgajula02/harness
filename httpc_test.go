package main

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
		resp, err := doHTTP(context.Background(), "POST", srv.URL+"/x", nil,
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
