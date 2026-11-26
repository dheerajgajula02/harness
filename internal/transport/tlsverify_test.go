package transport

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// An untrusted self-signed server must be rejected.
func TestTLSRejectsUntrusted(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: leanTLSConfig()}}
	if _, err := c.Get(srv.URL); err == nil {
		t.Fatal("untrusted certificate was accepted")
	}
}

// A real certificate must verify for its own name and be rejected for another name.
// Skipped when offline.
func TestTLSRealHost(t *testing.T) {
	const host = "ai-console-internal.dhcp.win"
	if _, err := net.DialTimeout("tcp", host+":443", 5*time.Second); err != nil {
		t.Skip("offline:", err)
	}
	cfg := leanTLSConfig()
	cfg.ServerName = host
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", host+":443", cfg)
	if err != nil {
		t.Fatalf("valid certificate rejected: %v", err)
	}
	cs := c.ConnectionState()
	c.Close()
	cs.ServerName = "example.com"
	if err := verifyConnection(cs); err == nil {
		t.Fatal("certificate accepted for the wrong hostname")
	}
	cs.ServerName = host
	cs.PeerCertificates = cs.PeerCertificates[:1] // drop intermediates: chain can't be built
	if err := verifyConnection(cs); err == nil && len(c.ConnectionState().PeerCertificates) > 1 {
		t.Fatal("chain without intermediates was accepted")
	}
}
