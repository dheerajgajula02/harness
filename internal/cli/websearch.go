package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"harness/internal/transport"
)

// websearch: web search through a SearXNG instance's JSON API, the backend jcode's websearch
// uses. The tool is offered to the model only when a URL is set ("searxng_url" in config.json,
// or HARNESS_SEARXNG_URL); otherwise it costs nothing, not even schema tokens. One GET per
// search through httpc.go; nothing runs between searches.

var searxURL string

const (
	webSearchDefault = 8
	webSearchMax     = 20
	webSnippetMax    = 300
)

var webSearchSchema = toolSchema("websearch",
	"Search the web. Returns titles, URLs and snippets; fetch a page with another tool if the snippets aren't enough.",
	`{"type":"object","properties":{"query":{"type":"string"},"max_results":{"type":"integer","description":"default 8, at most 20"},"time_range":{"type":"string","enum":["day","week","month","year"]}},"required":["query"]}`)

// setupWebSearch reads the SearXNG URL; the environment overrides config.json.
func setupWebSearch(cfg *Config, ui *UI) {
	u := cfg.Settings.SearxngURL
	if v := os.Getenv("HARNESS_SEARXNG_URL"); v != "" {
		u = v
	}
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	searxURL = ""
	if u == "" {
		return
	}
	if p, err := url.Parse(u); err != nil || p.Host == "" || p.Scheme != "http" && p.Scheme != "https" {
		ui.Warn("websearch: searxng_url must be an http:// or https:// URL, got " + u)
		return
	}
	searxURL = u
}

func runWebSearch(ctx context.Context, args json.RawMessage) (string, error) {
	var a struct {
		Query      string `json:"query"`
		MaxResults int    `json:"max_results"`
		TimeRange  string `json:"time_range"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}
	q := strings.TrimSpace(a.Query)
	if q == "" {
		return "", errors.New("query is required")
	}
	n := a.MaxResults
	if n <= 0 {
		n = webSearchDefault
	}
	n = min(n, webSearchMax)
	v := url.Values{"q": {q}, "format": {"json"}}
	switch a.TimeRange {
	case "day", "week", "month", "year":
		v.Set("time_range", a.TimeRange)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := transport.Do(ctx, "GET", searxURL+"/search?"+v.Encode(), [][2]string{{"Accept", "application/json"}}, nil)
	if err != nil {
		return "", fmt.Errorf("SearXNG at %s: %w", searxURL, err)
	}
	defer resp.Body.Close()
	if resp.Status != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		msg := fmt.Sprintf("SearXNG: HTTP %d: %s", resp.Status, truncate(string(b), 200))
		if resp.Status == 403 {
			msg += " (the instance must allow format json: search.formats in its settings.yml)"
		}
		return "", errors.New(msg)
	}
	var body struct {
		Results []struct {
			Title         string `json:"title"`
			URL           string `json:"url"`
			Content       string `json:"content"`
			PublishedDate string `json:"publishedDate"`
		} `json:"results"`
		Answers   []json.RawMessage `json:"answers"` // strings, or {"answer": ...} in newer versions
		Infoboxes []struct {
			Infobox string `json:"infobox"`
			Content string `json:"content"`
			ID      string `json:"id"`
		} `json:"infoboxes"`
		Suggestions []string            `json:"suggestions"`
		Unresp      [][]json.RawMessage `json:"unresponsive_engines"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("SearXNG: bad reply: %w", err)
	}
	var b strings.Builder
	for _, raw := range body.Answers {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			var o struct {
				Answer string `json:"answer"`
			}
			json.Unmarshal(raw, &o)
			s = o.Answer
		}
		if s = clip(s, 500); s != "" {
			fmt.Fprintf(&b, "Answer: %s\n", s)
		}
	}
	for _, ib := range body.Infoboxes {
		if ib.Infobox != "" && ib.Content != "" {
			fmt.Fprintf(&b, "Infobox %s: %s %s\n", clip(ib.Infobox, 100), clip(ib.Content, 500), ib.ID)
		}
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	shown := 0
	for _, r := range body.Results {
		if shown == n {
			break
		}
		if r.URL == "" {
			continue
		}
		shown++
		fmt.Fprintf(&b, "%d. %s\n   %s\n", shown, clip(r.Title, 200), r.URL)
		if d := r.PublishedDate; len(d) >= 10 {
			fmt.Fprintf(&b, "   published %s\n", d[:10])
		}
		if c := clip(r.Content, webSnippetMax); c != "" {
			fmt.Fprintf(&b, "   %s\n", c)
		}
	}
	if shown == 0 {
		fmt.Fprintf(&b, "no results for %q", q)
		if len(body.Suggestions) > 0 {
			fmt.Fprintf(&b, "; suggestions: %s", strings.Join(body.Suggestions[:min(5, len(body.Suggestions))], ", "))
		}
		if len(body.Unresp) > 0 {
			fmt.Fprintf(&b, " (%d search engines didn't respond)", len(body.Unresp))
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// clip collapses whitespace and cuts s to at most n bytes without splitting a character.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}
