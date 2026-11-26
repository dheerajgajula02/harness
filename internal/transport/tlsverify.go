package transport

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"os"
	"sync"
)

// Lean certificate verification. Same system trust store and the same x509 verification,
// but only the root that issued the server's chain is parsed. Go's default parses every
// system root (and on Fedora, the cert directory too): ~4.5 MB and ~10 ms per process.

// Same bundle locations Go checks on Linux.
var rootBundles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/pki/tls/cacert.pem",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

var rootCache sync.Map // string(RawSubject) -> *x509.Certificate

func leanTLSConfig() *tls.Config {
	// InsecureSkipVerify only disables Go's built-in check; verifyConnection replaces it.
	return &tls.Config{InsecureSkipVerify: true, VerifyConnection: verifyConnection}
}

func verifyConnection(cs tls.ConnectionState) error {
	certs := cs.PeerCertificates
	if len(certs) == 0 {
		return errors.New("tls: server sent no certificates")
	}
	opts := x509.VerifyOptions{DNSName: cs.ServerName, Intermediates: x509.NewCertPool()}
	for _, c := range certs[1:] {
		opts.Intermediates.AddCert(c)
	}
	roots := x509.NewCertPool()
	found := false
	for _, c := range certs {
		if r := findRoot(c.RawIssuer); r != nil {
			roots.AddCert(r)
			found = true
		}
	}
	if found {
		opts.Roots = roots
		if _, err := certs[0].Verify(opts); err == nil {
			return nil
		}
	}
	// Fall back to Go's full system pool (cert directories, unusual chains).
	opts.Roots = nil
	_, err := certs[0].Verify(opts)
	return err
}

func findRoot(subject []byte) *x509.Certificate {
	if c, ok := rootCache.Load(string(subject)); ok {
		return c.(*x509.Certificate)
	}
	files := rootBundles
	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		files = []string{f}
	}
	for _, path := range files {
		if c := scanBundle(path, subject); c != nil {
			rootCache.Store(string(subject), c)
			return c
		}
	}
	return nil
}

// scanBundle streams a PEM bundle one certificate at a time and parses only certificates
// whose DER contains the wanted subject bytes.
func scanBundle(path string, subject []byte) *x509.Certificate {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var b64 []byte
	der := make([]byte, 0, 4096)
	in := false
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		switch {
		case bytes.HasPrefix(line, []byte("-----BEGIN CERTIFICATE")):
			in, b64 = true, b64[:0]
		case bytes.HasPrefix(line, []byte("-----END CERTIFICATE")):
			in = false
			if need := base64.StdEncoding.DecodedLen(len(b64)); cap(der) < need {
				der = make([]byte, need)
			}
			der = der[:cap(der)]
			n, err := base64.StdEncoding.Decode(der, b64)
			if err != nil || !bytes.Contains(der[:n], subject) {
				continue
			}
			if c, err := x509.ParseCertificate(bytes.Clone(der[:n])); err == nil && bytes.Equal(c.RawSubject, subject) {
				return c
			}
		case in:
			b64 = append(b64, line...)
		}
	}
	return nil
}
