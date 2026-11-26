package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRequestEffortField(t *testing.T) {
	for _, effort := range []string{"", "high"} {
		var buf bytes.Buffer
		req := &chatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}, ReasoningEffort: effort, Stream: true}
		if err := writeRequest(&buf, req); err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(buf.Bytes(), &body); err != nil {
			t.Fatalf("invalid JSON %q: %v", buf.String(), err)
		}
		got, present := body["reasoning_effort"]
		if effort == "" && present {
			t.Errorf("reasoning_effort sent although unset: %s", buf.String())
		}
		if effort != "" && got != effort {
			t.Errorf("reasoning_effort = %v, want %s", got, effort)
		}
	}
}

func TestEffortPerModel(t *testing.T) {
	conf := t.TempDir()
	cfg := &Config{ConfigDir: conf, Provider: "p", Model: "a",
		Auth: AuthFile{Providers: map[string]Provider{"p": {}}}}
	cfg.setEffort("high")
	cfg.setModel("p/b")
	if cfg.effort() != "" {
		t.Fatalf("model b inherited a's effort: %q", cfg.effort())
	}
	cfg.setEffort("low")
	cfg.setModel("p/a")
	if cfg.effort() != "high" {
		t.Fatalf("model a lost its effort: %q", cfg.effort())
	}
	if err := saveSettings(cfg); err != nil {
		t.Fatal(err)
	}
	var loaded Config
	loaded.ConfigDir = conf
	loadSettings(&loaded)
	want := map[string]string{"p/a": "high", "p/b": "low"}
	if !reflect.DeepEqual(loaded.Settings.Effort, want) {
		t.Fatalf("persisted %v, want %v", loaded.Settings.Effort, want)
	}
	cfg.setEffort("") // back to model default removes the entry
	if _, ok := cfg.Settings.Effort["p/a"]; ok {
		t.Fatal("default did not clear the saved effort")
	}
	os.Remove(filepath.Join(conf, "config.json"))
}

func TestFetchModelInfoEfforts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[
			{"id":"b-model","capabilities":{"reasoning":{"supported":true,"effort":["low","high"]}}},
			{"id":"a-plain","capabilities":{"reasoning":{"supported":false}}},
			{"id":"c-off","capabilities":{"reasoning":{"supported":false,"effort":["low"]}}},
			{"id":"d-none"}]}`))
	}))
	defer srv.Close()
	got, err := fetchModelInfo(srv.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	want := []ModelInfo{{ID: "a-plain"}, {ID: "b-model", Efforts: []string{"low", "high"}}, {ID: "c-off"}, {ID: "d-none"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}
