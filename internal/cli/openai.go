package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"time"

	"harness/internal/transport"
)

type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Usage is a reply's token counts. Providers report cache reads and writes under different names:
// OpenAI-style prompt_tokens_details, Anthropic's passed through a proxy, DeepSeek's hit count.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	PromptDetails    struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
	CacheHit   int `json:"prompt_cache_hit_tokens"`
}

func (u Usage) cached() int { return max(u.PromptDetails.CachedTokens, u.CacheRead, u.CacheHit) }

func (u Usage) cacheWrite() int { return max(u.PromptDetails.CacheWriteTokens, u.CacheWrite) }

type chatRequest struct {
	Model           string
	Messages        []Message
	Tools           []json.RawMessage
	MaxTokens       int
	ReasoningEffort string // only levels the model reports; empty = model default
	Stream          bool
	StreamOptions   struct {
		IncludeUsage bool `json:"include_usage"`
	}
	Transcript   []Message // if set, sent after Messages as one user message (see writeTranscript)
	ShortTools   bool      // in Transcript, cut long tool outputs
	CacheMarkers bool      // mark the system message and the last two messages (cache_markers)
}

// markedMessage is a message whose content carries a cache marker, as Anthropic-style caching
// through OpenAI-compatible APIs (OpenRouter, proxies) expects: content as one text part.
type markedMessage struct {
	Role    string `json:"role"`
	Content [1]struct {
		Type         string `json:"type"`
		Text         string `json:"text"`
		CacheControl struct {
			Type string `json:"type"`
		} `json:"cache_control"`
	} `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

// cacheMarks returns the messages that get a cache marker: the system message and the last two
// others with text (-1 for none).
func cacheMarks(msgs []Message) (sys, a, b int) {
	sys, a, b = -1, -1, -1
	if len(msgs) > 0 && msgs[0].Role == "system" && msgs[0].Content != "" {
		sys = 0
	}
	for j := len(msgs) - 1; j > sys && b < 0; j-- {
		if msgs[j].Content != "" {
			if a < 0 {
				a = j
			} else {
				b = j
			}
		}
	}
	return
}

func writeRequest(w io.Writer, req *chatRequest) error {
	bw := bufio.NewWriterSize(w, 16<<10)
	head, err := json.Marshal(struct {
		Model           string `json:"model"`
		MaxTokens       int    `json:"max_tokens,omitempty"`
		ReasoningEffort string `json:"reasoning_effort,omitempty"`
		Stream          bool   `json:"stream"`
		StreamOptions   any    `json:"stream_options"`
	}{req.Model, req.MaxTokens, req.ReasoningEffort, req.Stream, req.StreamOptions})
	if err != nil {
		return err
	}
	bw.Write(head[:len(head)-1])
	// Tool schemas are compact, valid JSON built once (toolSchema, compactSchema); written as they
	// are, instead of json.Marshal re-validating and copying all of them for every request.
	if len(req.Tools) > 0 {
		bw.WriteString(`,"tools":[`)
		for i, t := range req.Tools {
			if i > 0 {
				bw.WriteByte(',')
			}
			bw.Write(t)
		}
		bw.WriteByte(']')
	}
	bw.WriteString(`,"messages":[`)
	mSys, mA, mB := -1, -1, -1
	if req.CacheMarkers {
		mSys, mA, mB = cacheMarks(req.Messages)
	}
	for i := range req.Messages {
		if i > 0 {
			bw.WriteByte(',')
		}
		var b []byte
		var err error
		if m := &req.Messages[i]; i == mSys || i == mA || i == mB {
			mm := markedMessage{Role: m.Role, ReasoningContent: m.ReasoningContent, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID}
			mm.Content[0].Type, mm.Content[0].Text, mm.Content[0].CacheControl.Type = "text", m.Content, "ephemeral"
			b, err = json.Marshal(&mm)
		} else {
			b, err = json.Marshal(m)
		}
		if err != nil {
			return err
		}
		if _, err := bw.Write(b); err != nil {
			return err
		}
	}
	if req.Transcript != nil {
		if len(req.Messages) > 0 {
			bw.WriteByte(',')
		}
		writeTranscript(bw, req.Transcript, req.ShortTools)
	}
	bw.WriteString("]}")
	return bw.Flush()
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
}

type Client struct {
	cfg *Config
}

func NewClient(cfg *Config) *Client { return &Client{cfg: cfg} }

type StreamHandlers struct {
	OnText      func(string)
	OnReasoning func(string)
}

type httpError struct {
	code int
	body string
}

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.code, e.body) }

// errorCode sorts an error for programs (done's error_code), with the HTTP status if there was a
// response: auth, rate_limit, quota, network, timeout, context_length, model_not_found,
// provider, internal.
func errorCode(err error) (code string, status int) {
	var he *httpError
	if errors.As(err, &he) {
		b := strings.ToLower(he.body)
		has := func(words ...string) bool {
			for _, w := range words {
				if strings.Contains(b, w) {
					return true
				}
			}
			return false
		}
		switch {
		case isContextOverflow(err):
			return "context_length", he.code
		case he.code == 402, (he.code == 429 || he.code == 403) && has("quota", "billing", "credit", "balance", "exceeded your"):
			return "quota", he.code
		case he.code == 401 || he.code == 403:
			return "auth", he.code
		case he.code == 429:
			return "rate_limit", he.code
		case (he.code == 404 || he.code == 400) && has("model") &&
			has("not found", "not_found", "does not exist", "unknown model", "no such model", "invalid model"):
			return "model_not_found", he.code
		}
		return "provider", he.code
	}
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout", 0
	case ne != nil, errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.EPIPE):
		return "network", 0
	}
	if m := err.Error(); strings.Contains(m, "tls") || strings.Contains(m, "certificate") ||
		strings.HasPrefix(m, "bad chunk") || strings.HasPrefix(m, "bad status line") {
		return "network", 0
	}
	return "internal", 0
}

// retryBase is the first wait before a retry; it doubles each time (tests shorten it).
var retryBase = time.Second

// Stream sends one chat request and returns the assembled assistant message.
// It retries on network errors, 429 and 5xx, but only before any output was streamed.
func (c *Client) Stream(ctx context.Context, msgs []Message, tools []json.RawMessage, h StreamHandlers) (Message, Usage, error) {
	req := &chatRequest{Model: c.cfg.Model, Messages: msgs, Tools: tools, MaxTokens: c.cfg.MaxTokens,
		ReasoningEffort: c.cfg.effort(), Stream: true, CacheMarkers: c.cfg.CacheMarkers}
	req.StreamOptions.IncludeUsage = true
	return c.StreamReq(ctx, req, h)
}

// StreamReq is Stream for a prepared request.
func (c *Client) StreamReq(ctx context.Context, req *chatRequest, h StreamHandlers) (Message, Usage, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return Message{}, Usage{}, ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * retryBase):
			}
		}
		msg, usage, started, err := c.streamOnce(ctx, req, h)
		if err == nil || started || ctx.Err() != nil {
			return msg, usage, err
		}
		var he *httpError
		if errors.As(err, &he) && he.code != 429 && he.code < 500 {
			return msg, usage, err
		}
		lastErr = err
	}
	return Message{}, Usage{}, lastErr
}

func (c *Client) streamOnce(ctx context.Context, req *chatRequest, h StreamHandlers) (msg Message, usage Usage, started bool, err error) {
	defer func() {
		// Cancelling closes the connection; report that as cancellation, not a network error.
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	// The body is encoded one message at a time straight into the connection,
	// so at most one message's JSON is in memory instead of the whole conversation.
	resp, err := transport.Do(ctx, "POST", c.cfg.BaseURL+"/chat/completions", [][2]string{
		{"Content-Type", "application/json"},
		{"Accept", "text/event-stream"},
		{"Authorization", "Bearer " + c.cfg.APIKey},
	}, func(w io.Writer) error { return writeRequest(w, req) })
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.Status != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		err = &httpError{resp.Status, string(bytes.TrimSpace(b))}
		return
	}

	msg.Role = "assistant"
	var text, reasoning bytes.Buffer
	type partial struct {
		id, name string
		args     bytes.Buffer
	}
	var calls []*partial

	rd := bufio.NewReaderSize(resp.Body, 16<<10)
	for {
		line, rerr := rd.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) {
			data := bytes.TrimSpace(line[5:])
			if bytes.Equal(data, []byte("[DONE]")) {
				break
			}
			var ch streamChunk
			if json.Unmarshal(data, &ch) != nil {
				continue
			}
			if ch.Usage != nil {
				usage = *ch.Usage
			}
			for _, choice := range ch.Choices {
				d := choice.Delta
				if r := d.ReasoningContent + d.Reasoning; r != "" {
					started = true
					reasoning.WriteString(r)
					if h.OnReasoning != nil {
						h.OnReasoning(r)
					}
				}
				if d.Content != "" {
					started = true
					text.WriteString(d.Content)
					if h.OnText != nil {
						h.OnText(d.Content)
					}
				}
				for _, tc := range d.ToolCalls {
					started = true
					for len(calls) <= tc.Index {
						calls = append(calls, &partial{})
					}
					p := calls[tc.Index]
					if tc.ID != "" {
						p.id = tc.ID
					}
					p.name += tc.Function.Name
					p.args.WriteString(tc.Function.Arguments)
				}
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				err = rerr
			}
			break
		}
	}

	msg.Content = text.String()
	msg.ReasoningContent = reasoning.String()
	for i, p := range calls {
		if p.name == "" {
			continue
		}
		tc := ToolCall{ID: p.id, Type: "function"}
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), i)
		}
		tc.Function.Name = p.name
		tc.Function.Arguments = p.args.String()
		if tc.Function.Arguments == "" {
			tc.Function.Arguments = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, tc)
	}
	return
}
