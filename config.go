package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type Config struct {
	Provider  string
	APIKey    string
	BaseURL   string
	Model     string
	MaxTokens int
	ConfigDir string
	DataDir   string
	Auth      AuthFile
	Settings  Settings

	effortFlag   string // --effort for this run ("default": the model's own), never saved
	CacheMarkers bool   // the provider's cache_markers setting (see writeRequest)
}

// Provider is one OpenAI-compatible endpoint saved by `harness auth login`.
type Provider struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model,omitempty"`
	// CacheMarkers marks the system message and the last two messages for caching
	// ({"cache_control":{"type":"ephemeral"}}): some providers (Claude through OpenRouter or a
	// proxy) only cache with them.
	CacheMarkers bool `json:"cache_markers,omitempty"`
}

type AuthFile struct {
	Default   string              `json:"default"`
	Providers map[string]Provider `json:"providers"`
}

func authPath(cfg *Config) string { return filepath.Join(cfg.DataDir, "auth.json") }

func loadAuth(cfg *Config) {
	cfg.Auth = AuthFile{Providers: map[string]Provider{}}
	b, err := os.ReadFile(authPath(cfg))
	if err != nil {
		return
	}
	json.Unmarshal(b, &cfg.Auth)
	if cfg.Auth.Providers == nil {
		cfg.Auth.Providers = map[string]Provider{}
	}
}

func saveAuth(cfg *Config) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg.Auth, "", "  ")
	if err != nil {
		return err
	}
	tmp := authPath(cfg) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, authPath(cfg))
}

func (cfg *Config) providerNames() []string {
	names := make([]string, 0, len(cfg.Auth.Providers))
	for n := range cfg.Auth.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// useProvider switches the active endpoint. Model falls back to the provider's saved default.
func (cfg *Config) useProvider(name string) bool {
	p, ok := cfg.Auth.Providers[name]
	if !ok {
		return false
	}
	cfg.Provider, cfg.BaseURL, cfg.APIKey, cfg.Model, cfg.CacheMarkers = name, p.BaseURL, p.APIKey, p.Model, p.CacheMarkers
	return true
}

// setModel accepts "model" or "provider/model". A prefix only counts as a provider
// if one with that name is saved, since model IDs may contain slashes themselves.
func (cfg *Config) setModel(ref string) {
	if prov, model, ok := strings.Cut(ref, "/"); ok {
		if _, known := cfg.Auth.Providers[prov]; known {
			cfg.useProvider(prov)
			cfg.Model = model
			return
		}
	}
	cfg.Model = ref
}

func (cfg *Config) modelRef() string {
	if cfg.Provider == "" {
		return cfg.Model
	}
	return cfg.Provider + "/" + cfg.Model
}

// loadConfig: saved provider from auth.json, the /config default model, then HARNESS_* env vars.
func loadConfig() Config {
	home, _ := os.UserHomeDir()
	cfgDir := os.Getenv("XDG_CONFIG_HOME")
	if cfgDir == "" {
		cfgDir = filepath.Join(home, ".config")
	}
	dataDir := os.Getenv("XDG_DATA_HOME")
	if dataDir == "" {
		dataDir = filepath.Join(home, ".local", "share")
	}
	maxTok, _ := strconv.Atoi(os.Getenv("HARNESS_MAX_TOKENS"))
	if maxTok <= 0 {
		maxTok = 32000
	}
	cfg := Config{
		MaxTokens: maxTok,
		ConfigDir: filepath.Join(cfgDir, "harness"),
		DataDir:   filepath.Join(dataDir, "harness"),
	}
	loadAuth(&cfg)
	loadSettings(&cfg)
	name := os.Getenv("HARNESS_PROVIDER")
	if name == "" {
		name = cfg.Auth.Default
	}
	cfg.useProvider(name)
	// Precedence: -m flag > HARNESS_MODEL > HARNESS_PROVIDER > /config default > login default.
	if cfg.Settings.Model != "" && os.Getenv("HARNESS_PROVIDER") == "" {
		cfg.setModel(cfg.Settings.Model)
	}
	if v := os.Getenv("HARNESS_BASE_URL"); v != "" {
		cfg.BaseURL = v
	}
	if v := os.Getenv("HARNESS_API_KEY"); v != "" {
		cfg.APIKey = v
	}
	if v := os.Getenv("HARNESS_MODEL"); v != "" {
		cfg.setModel(v)
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return cfg
}
