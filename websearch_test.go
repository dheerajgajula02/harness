package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func fakeSearx(t *testing.T) (*httptest.Server, *[]string) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Path != "/search" || q.Get("format") != "json" {
			http.Error(w, "Forbidden", 403)
			return
		}
		switch q.Get("q") {
		case "none":
			fmt.Fprint(w, `{"results":[],"answers":[],"infoboxes":[],"suggestions":["nine","nun"],"unresponsive_engines":[["brave","Suspended: too many requests"]]}`)
			return
		case "forbidden":
			http.Error(w, "Forbidden", 403)
			return
		}
		var res []map[string]any
		for i := 0; i < 30; i++ {
			res = append(res, map[string]any{"title": fmt.Sprintf("Result\n %d", i), "url": fmt.Sprintf("https://ex.com/%d", i),
				"content": strings.Repeat("é", 400), "publishedDate": nil, "engines": []string{"google"}, "score": 1.0})
		}
		res[0]["publishedDate"] = "2025-02-11T00:00:00"
		res[1]["url"] = ""
		json.NewEncoder(w).Encode(map[string]any{"query": q.Get("q"), "results": res,
			"answers":   []any{"plain answer", map[string]any{"answer": "object answer", "url": "https://a"}},
			"infoboxes": []any{map[string]any{"infobox": "Go", "content": "A language.", "id": "https://go.dev"}}})
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func TestWebSearch(t *testing.T) {
	srv, queries := fakeSearx(t)
	t.Setenv("HARNESS_SEARXNG_URL", srv.URL+"/")
	setupWebSearch(&Config{}, quietUI())
	t.Cleanup(func() { searxURL = ""; allSchemas = nil })
	buildToolSchemas()
	offered := false
	for _, s := range allSchemas {
		offered = offered || strings.Contains(string(s), `"name":"websearch"`) && json.Valid(s)
	}
	if !offered {
		t.Fatal("websearch schema not offered")
	}

	out, err := dispatchTool(context.Background(), "websearch", json.RawMessage(`{"query":"go & c++ ünï","time_range":"month"}`))
	if err != nil {
		t.Fatal(err)
	}
	if q := (*queries)[0]; !strings.Contains(q, "q=go+%26+c%2B%2B+%C3%BCn%C3%AF") || !strings.Contains(q, "time_range=month") {
		t.Fatalf("query string %s", q)
	}
	for _, want := range []string{"Answer: plain answer\n", "Answer: object answer\n", "Infobox Go: A language. https://go.dev\n",
		"1. Result 0\n   https://ex.com/0\n   published 2025-02-11\n", "2. Result 2\n   https://ex.com/2\n", "8. Result 8\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "9. ") || !utf8.ValidString(out) || len(out) > 4000 {
		t.Fatalf("default 8 results, valid UTF-8, bounded size; got %d bytes:\n%s", len(out), out)
	}
	out, _ = dispatchTool(context.Background(), "websearch", json.RawMessage(`{"query":"x","max_results":100,"time_range":"bogus"}`))
	if !strings.Contains(out, "\n20. ") || strings.Contains(out, "\n21. ") || strings.Contains((*queries)[1], "time_range") {
		t.Fatalf("max_results should cap at 20 and bad time_range be dropped: %s\n%s", (*queries)[1], out)
	}
	out, err = dispatchTool(context.Background(), "websearch", json.RawMessage(`{"query":"none"}`))
	if err != nil || out != `no results for "none"; suggestions: nine, nun (1 search engines didn't respond)` {
		t.Fatalf("%q %v", out, err)
	}
	if _, err = dispatchTool(context.Background(), "websearch", json.RawMessage(`{"query":"forbidden"}`)); err == nil ||
		!strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "format json") {
		t.Fatalf("403: %v", err)
	}
	if _, err = dispatchTool(context.Background(), "websearch", json.RawMessage(`{"query":"  "}`)); err == nil {
		t.Fatal("empty query should fail")
	}
}

func TestWebSearchOff(t *testing.T) {
	t.Setenv("HARNESS_SEARXNG_URL", "")
	setupWebSearch(&Config{}, quietUI())
	allSchemas = nil
	t.Cleanup(func() { allSchemas = nil })
	for _, s := range toolSchemas() {
		if strings.Contains(string(s), `"websearch"`) {
			t.Fatal("websearch offered without a URL")
		}
	}
	if _, err := dispatchTool(context.Background(), "websearch", json.RawMessage(`{"query":"x"}`)); err == nil {
		t.Fatal("websearch should be unknown without a URL")
	}
	setupWebSearch(&Config{Settings: Settings{SearxngURL: "192.0.2.1:8888"}}, quietUI())
	if searxURL != "" {
		t.Fatal("a URL without scheme should be refused")
	}
	setupWebSearch(&Config{Settings: Settings{SearxngURL: "http://192.0.2.1:8888/"}}, quietUI())
	if searxURL != "http://192.0.2.1:8888" {
		t.Fatalf("config URL: %q", searxURL)
	}
	searxURL = ""
}

func TestClip(t *testing.T) {
	if got := clip("ab  c\n d", 100); got != "ab c d" {
		t.Fatal(got)
	}
	if got := clip("aé", 2); got != "a..." {
		t.Fatalf("%q", got)
	}
}
