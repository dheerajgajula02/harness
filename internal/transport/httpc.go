package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Minimal HTTP/1.1 client: only what an OpenAI-compatible API and remote MCP servers need
// (GET/POST/DELETE, streamed responses, chunked or Content-Length bodies, two kept-alive
// connections). It replaces net/http, which carries HTTP/2, cookies, multipart, compression and
// proxy support. Not supported: HTTP(S)_PROXY, redirects, compressed responses.

const userAgent = "harness/0.1"

const (
	idleTimeout = 60 * time.Second
	idleMax     = 2 // the model API and one remote MCP server keep their connections side by side
)

type conn struct {
	key string
	c   net.Conn
	br  *bufio.Reader
	bw  *bufio.Writer
	at  time.Time
}

var idle struct {
	sync.Mutex
	c [idleMax]*conn
}

func takeIdle(key string) *conn {
	idle.Lock()
	defer idle.Unlock()
	var found *conn
	for i, c := range idle.c {
		switch {
		case c == nil:
		case time.Since(c.at) > idleTimeout:
			c.c.Close()
			idle.c[i] = nil
		case found == nil && c.key == key:
			found, idle.c[i] = c, nil
		}
	}
	return found
}

// putIdle keeps c for reuse: in place of an older connection to the same host, else in a free
// slot, else in place of the least recently used one.
func putIdle(c *conn) {
	c.at = time.Now()
	idle.Lock()
	slot := -1
	for i, o := range idle.c {
		if o != nil && o.key == c.key {
			slot = i
			break
		}
		if slot < 0 && o == nil {
			slot = i
		}
	}
	if slot < 0 {
		slot = 0
		for i, o := range idle.c {
			if o.at.Before(idle.c[slot].at) {
				slot = i
			}
		}
	}
	old := idle.c[slot]
	idle.c[slot] = c
	idle.Unlock()
	if old != nil {
		old.c.Close()
	}
}

func dial(ctx context.Context, u *url.URL, key string) (*conn, error) {
	d := net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	nc, err := d.DialContext(ctx, "tcp", key)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "https" {
		cfg := leanTLSConfig()
		cfg.ServerName = u.Hostname()
		tc := tls.Client(nc, cfg)
		hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = tc.HandshakeContext(hctx)
		cancel()
		if err != nil {
			nc.Close()
			return nil, err
		}
		nc = tc
	}
	return &conn{key: key, c: nc, br: bufio.NewReaderSize(nc, 16<<10), bw: bufio.NewWriterSize(nc, 16<<10)}, nil
}

type Response struct {
	Status int
	Body   io.ReadCloser
	header [][2]string // lower-cased name, value
}

// Header returns the value of a response header; name must be lower case.
func (r *Response) Header(name string) string {
	for _, h := range r.header {
		if h[0] == name {
			return h[1]
		}
	}
	return ""
}

// Do sends one request. body may be nil; if set it is streamed with chunked encoding
// and may be called twice (a stale kept-alive connection is retried once on a new one).
func Do(ctx context.Context, method, rawURL string, headers [][2]string, body func(io.Writer) error) (*Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	key := u.Host
	if u.Port() == "" {
		key = net.JoinHostPort(u.Hostname(), map[string]string{"http": "80", "https": "443"}[u.Scheme])
	}
	for attempt := 0; ; attempt++ {
		c := takeIdle(key)
		reused := c != nil
		if c == nil {
			if c, err = dial(ctx, u, key); err != nil {
				return nil, err
			}
		}
		resp, noResponse, err := roundTrip(ctx, c, method, u, headers, body)
		if err == nil {
			return resp, nil
		}
		c.c.Close()
		// A kept-alive connection the server already closed fails before any response byte.
		if !reused || !noResponse || attempt > 0 || ctx.Err() != nil {
			return nil, err
		}
	}
}

// roundTrip writes the request and reads the response head. noResponse reports that the
// failure happened before any response byte arrived, so retrying on a new connection is safe.
func roundTrip(ctx context.Context, c *conn, method string, u *url.URL, headers [][2]string, body func(io.Writer) error) (resp *Response, noResponse bool, err error) {
	stop := context.AfterFunc(ctx, func() { c.c.Close() })
	fail := func(err error, noResp bool) (*Response, bool, error) {
		stop()
		return nil, noResp, err
	}

	w := c.bw
	fmt.Fprintf(w, "%s %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: %s\r\n", method, u.RequestURI(), u.Host, userAgent)
	for _, h := range headers {
		fmt.Fprintf(w, "%s: %s\r\n", h[0], h[1])
	}
	if body != nil {
		w.WriteString("Transfer-Encoding: chunked\r\n\r\n")
		if err := body(chunkWriter{w}); err != nil {
			return fail(err, true)
		}
		w.WriteString("0\r\n\r\n")
	} else {
		w.WriteString("\r\n")
	}
	if err := w.Flush(); err != nil {
		return fail(err, true)
	}

	var status int
	var clen int64 = -1
	chunked, closeConn := false, false
	var hdr [][2]string
	for {
		hdr = hdr[:0]
		line, err := c.br.ReadString('\n')
		if err != nil {
			return fail(err, status == 0)
		}
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/1.") {
			return fail(fmt.Errorf("bad status line %q", strings.TrimSpace(line)), false)
		}
		status, _ = strconv.Atoi(f[1])
		closeConn = f[0] == "HTTP/1.0"
		for {
			h, err := c.br.ReadString('\n')
			if err != nil {
				return fail(err, false)
			}
			h = strings.TrimSpace(h)
			if h == "" {
				break
			}
			k, v, _ := strings.Cut(h, ":")
			v = strings.TrimSpace(v)
			k = strings.ToLower(strings.TrimSpace(k))
			if len(hdr) < 64 {
				hdr = append(hdr, [2]string{k, v})
			}
			switch k {
			case "content-length":
				clen, _ = strconv.ParseInt(v, 10, 64)
			case "transfer-encoding":
				chunked = strings.Contains(strings.ToLower(v), "chunked")
			case "connection":
				closeConn = closeConn || strings.EqualFold(v, "close")
			}
		}
		if status >= 200 || status == 101 {
			break
		}
		clen, chunked = -1, false // skip 1xx interim responses
	}

	var r io.Reader
	switch {
	case method == "HEAD" || status == 204 || status == 304:
		r = strings.NewReader("")
	case chunked:
		r = &chunkedReader{r: c.br}
	case clen >= 0:
		r = io.LimitReader(c.br, clen)
	default:
		r, closeConn = c.br, true
	}
	return &Response{Status: status, Body: &respBody{r: r, c: c, stop: stop, reusable: !closeConn}, header: hdr}, false, nil
}

type respBody struct {
	r        io.Reader
	c        *conn
	stop     func() bool
	reusable bool
	eof      bool
	closed   bool
}

func (b *respBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		b.eof = true
	}
	return n, err
}

// Close returns the connection for reuse only if the body was fully read.
func (b *respBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	if !b.eof && b.reusable {
		// Callers often stop at a protocol marker (SSE [DONE]) just before the body's end.
		// Drain the few remaining bytes so the connection can be reused without a new handshake.
		b.c.c.SetReadDeadline(time.Now().Add(time.Second))
		io.Copy(io.Discard, io.LimitReader(b, 64<<10))
		b.c.c.SetReadDeadline(time.Time{})
	}
	if b.stop() && b.eof && b.reusable {
		putIdle(b.c)
		return nil
	}
	return b.c.c.Close()
}

type chunkWriter struct{ w *bufio.Writer }

func (cw chunkWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	fmt.Fprintf(cw.w, "%x\r\n", len(p))
	cw.w.Write(p)
	_, err := cw.w.WriteString("\r\n")
	return len(p), err
}

type chunkedReader struct {
	r    *bufio.Reader
	left int64
	done bool
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	for c.left == 0 {
		if c.done {
			return 0, io.EOF
		}
		line, err := c.r.ReadSlice('\n')
		if err != nil {
			return 0, err
		}
		line = bytes.TrimSpace(line)
		if i := bytes.IndexByte(line, ';'); i >= 0 {
			line = line[:i]
		}
		n, err := strconv.ParseInt(string(line), 16, 64)
		if err != nil || n < 0 {
			return 0, errors.New("bad chunk size")
		}
		if n == 0 {
			for { // trailers end with an empty line
				l, err := c.r.ReadSlice('\n')
				if err != nil {
					return 0, err
				}
				if len(bytes.TrimSpace(l)) == 0 {
					break
				}
			}
			c.done = true
			return 0, io.EOF
		}
		c.left = n
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left == 0 && err == nil {
		var crlf [2]byte
		if _, err = io.ReadFull(c.r, crlf[:]); err == nil && string(crlf[:]) != "\r\n" {
			err = errors.New("bad chunk terminator")
		}
	}
	return n, err
}
