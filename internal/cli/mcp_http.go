package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"harness/internal/transport"
)

// MCP servers reached by URL ("Streamable HTTP", protocol 2025-06-18): every JSON-RPC message is
// one POST, and the reply comes back as JSON or as an SSE stream carrying it. No process runs on
// this machine; a server counts as running while its session is open. The session is closed
// (DELETE) after idle_secs without calls, on Ctrl-C during a call, and when harness exits, the
// same points where a local server is stopped. Requests go through httpc.go, not net/http.

var errSessionGone = errors.New("session expired")

// rpcError is an error the server returned for a request; the session itself is fine.
type rpcError struct{ msg string }

func (e *rpcError) Error() string { return e.msg }

func (s *mcpServer) httpStartLocked(ctx context.Context) error {
	s.session, s.proto = "", ""
	raw, err := s.httpRequestLocked(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocol,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "harness", "version": version},
	})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var r struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	json.Unmarshal(raw, &r)
	s.proto = r.ProtocolVersion
	if s.proto == "" || !headerSafe(s.proto) {
		s.proto = mcpProtocol
	}
	s.up, s.started = true, time.Now()
	if _, err := s.httpPost(ctx, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, 0); err != nil {
		s.httpCloseLocked(false)
		return fmt.Errorf("initialized: %w", err)
	}
	return nil
}

// httpRequestLocked sends one request and waits for its reply, within the server's timeout.
// A session the server no longer knows is opened again and the request sent once more.
func (s *mcpServer) httpRequestLocked(parent context.Context, method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(parent, s.timeout())
	defer cancel()
	send := func() (json.RawMessage, error) {
		s.nextID++
		return s.httpPost(ctx, map[string]any{"jsonrpc": "2.0", "id": s.nextID, "method": method, "params": params}, s.nextID)
	}
	res, err := send()
	if errors.Is(err, errSessionGone) && method != "initialize" {
		s.httpCloseLocked(false)
		if err = s.httpStartLocked(ctx); err == nil {
			res, err = send()
		}
	}
	var re *rpcError
	switch {
	case err == nil:
		return res, nil
	case errors.As(err, &re):
		return nil, fmt.Errorf("%s: %w", method, err)
	case parent.Err() != nil: // Ctrl-C: tell the server to drop the call along with the session
		s.httpCloseLocked(true)
		return nil, parent.Err()
	case ctx.Err() != nil:
		s.httpCloseLocked(true)
		return nil, fmt.Errorf("%s timed out after %s", method, s.timeout())
	}
	s.httpCloseLocked(false) // unreachable or broken: start over on the next call
	return nil, err
}

func (s *mcpServer) httpHeaders() [][2]string {
	h := [][2]string{{"Content-Type", "application/json"}, {"Accept", "application/json, text/event-stream"}}
	if s.session != "" {
		h = append(h, [2]string{"Mcp-Session-Id", s.session})
	}
	if s.proto != "" {
		h = append(h, [2]string{"MCP-Protocol-Version", s.proto})
	}
	for k, v := range s.conf.Headers {
		if headerSafe(k) && headerSafe(v) {
			h = append(h, [2]string{k, v})
		}
	}
	return h
}

// headerSafe rejects values that would break the request head (line breaks, control bytes).
func headerSafe(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < ' ' && v[i] != '\t' || v[i] == 0x7f {
			return false
		}
	}
	return true
}

// httpPost sends msg. For a request (id > 0) it returns the matching reply's result; for a
// notification or a reply of ours (id == 0) only whether the server accepted it.
func (s *mcpServer) httpPost(ctx context.Context, msg any, id int) (json.RawMessage, error) {
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	resp, err := transport.Do(ctx, "POST", s.conf.URL, s.httpHeaders(),
		func(w io.Writer) error { _, err := w.Write(b); return err })
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if sid := resp.Header("mcp-session-id"); sid != "" && s.session == "" {
		if !headerSafe(sid) || len(sid) > 256 {
			return nil, errors.New("server sent an invalid session id")
		}
		s.session = sid
	}
	switch {
	case resp.Status == 404 && s.session != "":
		return nil, errSessionGone
	case resp.Status < 200 || resp.Status > 299:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.Status, truncate(string(bytes.TrimSpace(body)), 300))
	case id == 0:
		return nil, nil
	case resp.Status != 200:
		return nil, fmt.Errorf("no reply (HTTP %d)", resp.Status)
	}
	if strings.HasPrefix(strings.ToLower(resp.Header("content-type")), "text/event-stream") {
		return s.readEvents(ctx, resp.Body, id)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, mcpMsgMax+1))
	if err != nil {
		return nil, err
	}
	if len(body) > mcpMsgMax {
		return nil, fmt.Errorf("reply larger than %d MB", mcpMsgMax>>20)
	}
	res, ok, err := s.handleMsg(ctx, body, id)
	if !ok && err == nil {
		err = errors.New("the server's reply didn't answer the request")
	}
	return res, err
}

// readEvents reads an SSE stream until the reply to id arrives. Only data lines are kept, and an
// event over mcpMsgMax is skipped without being buffered.
func (s *mcpServer) readEvents(ctx context.Context, body io.Reader, id int) (json.RawMessage, error) {
	rd := bufio.NewReaderSize(body, 16<<10)
	var ev []byte
	inData, lineStart, tooBig := false, true, false
	dispatch := func() (json.RawMessage, bool, error) {
		defer func() { ev, tooBig = ev[:0], false }()
		if tooBig {
			return nil, false, nil
		}
		return s.handleMsg(ctx, ev, id)
	}
	for {
		chunk, err := rd.ReadSlice('\n')
		if lineStart {
			inData = false
			if line := bytes.TrimRight(chunk, "\r\n"); len(line) == 0 && err == nil {
				if res, ok, herr := dispatch(); ok || herr != nil {
					return res, herr
				}
				continue
			} else if bytes.HasPrefix(line, []byte("data:")) {
				inData, chunk = true, bytes.TrimPrefix(chunk[5:], []byte(" "))
				if len(ev) > 0 {
					ev = append(ev, '\n')
				}
			}
		}
		if inData && !tooBig {
			if len(ev)+len(chunk) > mcpMsgMax {
				tooBig, ev = true, ev[:0]
			} else {
				ev = append(ev, chunk...)
			}
		}
		lineStart = err != bufio.ErrBufferFull
		if inData && lineStart {
			ev = bytes.TrimRight(ev, "\r\n")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if len(ev) > 0 {
				if res, ok, herr := dispatch(); ok || herr != nil {
					return res, herr
				}
			}
			if err == io.EOF {
				err = errors.New("the server closed the stream without replying")
			}
			return nil, err
		}
	}
}

// handleMsg looks at one message from the server: the reply to id (ok), a request to answer, or
// anything else to ignore.
func (s *mcpServer) handleMsg(ctx context.Context, b []byte, id int) (json.RawMessage, bool, error) {
	var m rpcMsg
	if len(b) == 0 || json.Unmarshal(b, &m) != nil {
		return nil, false, nil
	}
	switch {
	case m.Method != "" && m.ID != nil: // the server asks us something: only ping is supported
		reply := map[string]any{"jsonrpc": "2.0", "id": m.ID}
		if m.Method == "ping" {
			reply["result"] = map[string]any{}
		} else {
			reply["error"] = map[string]any{"code": -32601, "message": "not supported by harness"}
		}
		s.httpPost(ctx, reply, 0)
		return nil, false, nil
	case m.Method != "" || m.ID == nil: // notification
		return nil, false, nil
	}
	var got int
	if json.Unmarshal(*m.ID, &got) != nil || got != id {
		return nil, false, nil
	}
	if m.Error != nil {
		return nil, true, &rpcError{m.Error.Message}
	}
	return m.Result, true, nil
}

// httpCloseLocked forgets the session; with tell, the server is asked to end it too (best effort,
// briefly, so a server that has gone away doesn't hold up Ctrl-C or exit).
func (s *mcpServer) httpCloseLocked(tell bool) {
	if tell && s.session != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if resp, err := transport.Do(ctx, "DELETE", s.conf.URL, s.httpHeaders(), nil); err == nil {
			resp.Body.Close()
		}
		cancel()
	}
	s.up, s.session, s.proto = false, "", ""
}
