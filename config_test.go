package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModelPrecedence(t *testing.T) {
	data, conf := t.TempDir(), t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CONFIG_HOME", conf)
	for _, k := range []string{"HARNESS_PROVIDER", "HARNESS_MODEL", "HARNESS_BASE_URL", "HARNESS_API_KEY"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	os.MkdirAll(filepath.Join(data, "harness"), 0o700)
	os.WriteFile(filepath.Join(data, "harness", "auth.json"), []byte(`{"default":"p1","providers":{
		"p1":{"base_url":"https://one/v1","api_key":"k1","model":"m1"},
		"p2":{"base_url":"https://two/v1","api_key":"k2","model":"m2"}}}`), 0o600)

	check := func(name, wantRef, wantURL string) {
		t.Helper()
		cfg := loadConfig()
		if cfg.modelRef() != wantRef || cfg.BaseURL != wantURL {
			t.Errorf("%s: got %s @ %s, want %s @ %s", name, cfg.modelRef(), cfg.BaseURL, wantRef, wantURL)
		}
	}
	check("login default", "p1/m1", "https://one/v1")

	cfg := loadConfig()
	cfg.Settings.Model = "p2/fast"
	if err := saveSettings(&cfg); err != nil {
		t.Fatal(err)
	}
	check("/config default switches provider and model", "p2/fast", "https://two/v1")

	t.Setenv("HARNESS_PROVIDER", "p1")
	check("HARNESS_PROVIDER beats /config", "p1/m1", "https://one/v1")
	os.Unsetenv("HARNESS_PROVIDER")

	t.Setenv("HARNESS_MODEL", "p1/other")
	check("HARNESS_MODEL beats /config", "p1/other", "https://one/v1")
	os.Unsetenv("HARNESS_MODEL")

	cfg = loadConfig()
	cfg.Settings.ShowThinking = true
	saveSettings(&cfg)
	if cfg = loadConfig(); !cfg.Settings.ShowThinking || cfg.modelRef() != "p2/fast" {
		t.Errorf("settings not persisted: %+v", cfg.Settings)
	}
}
