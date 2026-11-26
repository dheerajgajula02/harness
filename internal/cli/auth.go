package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"harness/internal/transport"
)

const authHelp = `usage:
  harness auth login [--name N] [--base-url URL] [--api-key KEY] [--model M]
                         add or update a provider (prompts for anything not given)
  harness auth add NAME --base-url URL --model M --key-stdin [--default] [--cache-markers]
                         add or update a provider without prompts (the key is read from stdin)
  harness auth list [--json]  show saved providers (never their keys)
  harness auth default N make provider N the default
  harness auth logout N  remove provider N
  harness models [--json]  list models for every saved provider`

var stdin = bufio.NewReader(os.Stdin)

func ask(prompt, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", prompt, def)
	} else {
		fmt.Printf("%s: ", prompt)
	}
	line, _ := stdin.ReadString('\n')
	if line = strings.TrimSpace(line); line == "" {
		return def
	}
	return line
}

// askSecret reads a line with terminal echo turned off (via stty, to avoid a dependency).
func askSecret(prompt string) string {
	fmt.Printf("%s: ", prompt)
	stty := func(arg string) {
		c := exec.Command("stty", arg)
		c.Stdin = os.Stdin
		c.Run()
	}
	stty("-echo")
	line, _ := stdin.ReadString('\n')
	stty("echo")
	fmt.Println()
	return strings.TrimSpace(line)
}

func mask(key string) string {
	if len(key) <= 8 {
		return "****"
	}
	return key[:3] + "..." + key[len(key)-4:]
}

func fetchModels(baseURL, key string) ([]string, error) {
	infos, err := fetchModelInfo(baseURL, key)
	ids := make([]string, len(infos))
	for i, m := range infos {
		ids[i] = m.ID
	}
	return ids, err
}

// ModelInfo is what /models reports per model. Efforts lists the reasoning_effort values the
// model accepts (the API rejects any other value), empty if it has no effort setting.
type ModelInfo struct {
	ID      string
	Efforts []string
	Context int // context window in tokens, 0 if the provider doesn't say
}

// flexInt reads a count given as a number or a string, and ignores anything else, so an odd
// field in one provider's list never breaks the whole list.
type flexInt int

func (n *flexInt) UnmarshalJSON(b []byte) error {
	if v, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64); err == nil && v >= 1 && v < 1e10 {
		*n = flexInt(v)
	}
	return nil
}

// flexLimit is {"context": N} (models.dev style); anything else is ignored.
type flexLimit struct{ Context flexInt }

func (l *flexLimit) UnmarshalJSON(b []byte) error {
	var v struct {
		Context flexInt `json:"context"`
	}
	if json.Unmarshal(b, &v) == nil {
		l.Context = v.Context
	}
	return nil
}

func fetchModelInfo(baseURL, key string) ([]ModelInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := transport.Do(ctx, "GET", strings.TrimRight(baseURL, "/")+"/models",
		[][2]string{{"Authorization", "Bearer " + key}}, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.Status != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &httpError{resp.Status, strings.TrimSpace(string(b))}
	}
	var body struct {
		Data []struct {
			ID           string `json:"id"`
			Capabilities struct {
				Reasoning struct {
					Supported bool     `json:"supported"`
					Effort    []string `json:"effort"`
				} `json:"reasoning"`
			} `json:"capabilities"`
			// Context window, under the names providers use for it.
			Limit         flexLimit `json:"limit"`
			ContextLength flexInt   `json:"context_length"`
			ContextWindow flexInt   `json:"context_window"`
			MaxModelLen   flexInt   `json:"max_model_len"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("bad /models response: %w", err)
	}
	out := make([]ModelInfo, 0, len(body.Data))
	for _, m := range body.Data {
		info := ModelInfo{ID: m.ID}
		if r := m.Capabilities.Reasoning; r.Supported {
			info.Efforts = r.Effort
		}
		for _, c := range []flexInt{m.Limit.Context, m.ContextLength, m.ContextWindow, m.MaxModelLen} {
			if c > 0 {
				info.Context = int(c)
				break
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// verifyEndpoint checks the key and returns the working base URL. If the URL lacks /v1
// and 404s, it retries with /v1 appended, since that is the most common mistake.
func verifyEndpoint(baseURL, key string) (string, []string, error) {
	baseURL = strings.TrimRight(baseURL, "/")
	models, err := fetchModels(baseURL, key)
	var he *httpError
	if errors.As(err, &he) && he.code == 404 && !strings.HasSuffix(baseURL, "/v1") {
		if m, err2 := fetchModels(baseURL+"/v1", key); err2 == nil {
			return baseURL + "/v1", m, nil
		}
	}
	return baseURL, models, err
}

func runAuth(cfg *Config, args []string) int {
	if len(args) == 0 {
		fmt.Println(authHelp)
		return 2
	}
	switch args[0] {
	case "login":
		return authLogin(cfg, args[1:])
	case "add":
		return authAdd(cfg, args[1:])
	case "list", "ls":
		names := cfg.providerNames()
		if len(args) > 1 && (args[1] == "--json" || args[1] == "-json") {
			for _, n := range names {
				p := cfg.Auth.Providers[n]
				b, _ := json.Marshal(struct {
					Provider     string `json:"provider"`
					BaseURL      string `json:"base_url"`
					Model        string `json:"model"`
					Default      bool   `json:"default"`
					CacheMarkers bool   `json:"cache_markers"`
				}{n, p.BaseURL, p.Model, n == cfg.Auth.Default, p.CacheMarkers})
				os.Stdout.Write(append(b, '\n'))
			}
			return 0
		}
		if len(names) == 0 {
			fmt.Println("no providers; run: harness auth login")
			return 0
		}
		for _, n := range names {
			p := cfg.Auth.Providers[n]
			def := " "
			if n == cfg.Auth.Default {
				def = "*"
			}
			fmt.Printf("%s %-16s %-45s key %s  model %s\n", def, n, p.BaseURL, mask(p.APIKey), p.Model)
		}
		fmt.Printf("\nstored in %s\n", authPath(cfg))
	case "default":
		if len(args) < 2 || cfg.Auth.Providers[args[1]] == (Provider{}) {
			fmt.Fprintln(os.Stderr, "unknown provider; see: harness auth list")
			return 1
		}
		cfg.Auth.Default = args[1]
		if err := saveAuth(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("default provider:", args[1])
	case "logout", "rm":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: harness auth logout <name>")
			return 2
		}
		if _, ok := cfg.Auth.Providers[args[1]]; !ok {
			fmt.Fprintln(os.Stderr, "unknown provider; see: harness auth list")
			return 1
		}
		delete(cfg.Auth.Providers, args[1])
		if cfg.Auth.Default == args[1] {
			cfg.Auth.Default = ""
			if names := cfg.providerNames(); len(names) > 0 {
				cfg.Auth.Default = names[0]
			}
		}
		if err := saveAuth(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("removed", args[1])
	default:
		fmt.Println(authHelp)
		return 2
	}
	return 0
}

func authLogin(cfg *Config, args []string) int {
	fs := flag.NewFlagSet("auth login", flag.ContinueOnError)
	name := fs.String("name", "", "provider name")
	baseURL := fs.String("base-url", "", "OpenAI-compatible base URL, e.g. https://host/v1")
	key := fs.String("api-key", "", "API key")
	model := fs.String("model", "", "default model")
	if fs.Parse(args) != nil {
		return 2
	}
	if *name == "" {
		*name = ask("Provider name", "default")
	}
	old := cfg.Auth.Providers[*name]
	if *baseURL == "" {
		*baseURL = ask("Base URL (OpenAI-compatible, e.g. https://api.example.com/v1)", old.BaseURL)
	}
	if *key == "" {
		*key = askSecret("API key (input hidden)")
		if *key == "" {
			*key = old.APIKey
		}
	}
	if *baseURL == "" || *key == "" {
		fmt.Fprintln(os.Stderr, "base URL and API key are required")
		return 1
	}

	fmt.Print("checking key... ")
	url, models, err := verifyEndpoint(*baseURL, *key)
	if err != nil {
		fmt.Println("failed:", err)
		if ask("Save anyway? (y/N)", "n") != "y" {
			return 1
		}
	} else {
		fmt.Printf("ok, %d models\n", len(models))
	}

	if *model == "" {
		def := old.Model
		if def == "" && len(models) > 0 {
			def = models[0]
		}
		for i, m := range models {
			fmt.Printf("  %d) %s\n", i+1, m)
		}
		*model = ask("Default model (number or name)", def)
		if n, err := strconv.Atoi(*model); err == nil && n >= 1 && n <= len(models) {
			*model = models[n-1]
		}
	}

	cfg.Auth.Providers[*name] = Provider{BaseURL: url, APIKey: *key, Model: *model, CacheMarkers: old.CacheMarkers}
	if cfg.Auth.Default == "" || len(cfg.Auth.Providers) == 1 ||
		ask(fmt.Sprintf("Make %q the default provider? (Y/n)", *name), "y") == "y" {
		cfg.Auth.Default = *name
	}
	if err := saveAuth(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("saved %s (%s, model %s) to %s\n", *name, url, *model, authPath(cfg))
	return 0
}

// authAdd saves a provider without a terminal (programs set harness up over SSH this way). The key
// comes on stdin, never in arguments (they show in ps). It isn't checked: harness models --json does.
func authAdd(cfg *Config, args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(os.Stderr, authHelp)
		return 2
	}
	name := args[0]
	fs := flag.NewFlagSet("auth add", flag.ContinueOnError)
	baseURL := fs.String("base-url", "", "OpenAI-compatible base URL, e.g. https://host/v1")
	model := fs.String("model", "", "default model")
	keyStdin := fs.Bool("key-stdin", false, "read the API key from stdin (its first line)")
	makeDefault := fs.Bool("default", false, "make it the default provider")
	markers := fs.Bool("cache-markers", false, "mark messages for caching (Claude through OpenRouter or a proxy)")
	if fs.Parse(args[1:]) != nil || fs.NArg() > 0 {
		return 2
	}
	if !validProviderName(name) {
		fmt.Fprintln(os.Stderr, "invalid provider name (letters, digits, - _ . only)")
		return 1
	}
	old := cfg.Auth.Providers[name]
	p := Provider{BaseURL: strings.TrimRight(cmp.Or(*baseURL, old.BaseURL), "/"), APIKey: old.APIKey,
		Model: cmp.Or(*model, old.Model), CacheMarkers: *markers}
	if *keyStdin {
		line, _ := bufio.NewReader(io.LimitReader(os.Stdin, 64<<10)).ReadString('\n')
		p.APIKey = strings.TrimSpace(line)
	}
	if p.BaseURL == "" || p.APIKey == "" || p.Model == "" {
		fmt.Fprintln(os.Stderr, "--base-url, --model and a key (--key-stdin) are required")
		return 1
	}
	cfg.Auth.Providers[name] = p
	if *makeDefault || cfg.Auth.Default == "" {
		cfg.Auth.Default = name
	}
	if err := saveAuth(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// runModels lists every provider's models; a provider that fails says why (with --json, as
// {"provider":..,"ok":false,"error_code":..}).
func runModels(cfg *Config, args []string) int {
	asJSON := len(args) == 1 && (args[0] == "--json" || args[0] == "-json")
	if len(args) > 0 && !asJSON {
		fmt.Fprintln(os.Stderr, "usage: harness models [--json]")
		return 2
	}
	names := cfg.providerNames()
	if len(names) == 0 {
		fmt.Fprintln(os.Stderr, "no providers; run: harness auth login")
		return 1
	}
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	for _, n := range names {
		p := cfg.Auth.Providers[n]
		models, err := fetchModelInfo(p.BaseURL, p.APIKey)
		if err != nil {
			code, status := errorCode(err)
			if asJSON {
				b, _ := json.Marshal(struct {
					Provider   string `json:"provider"`
					OK         bool   `json:"ok"`
					ErrorCode  string `json:"error_code"`
					HTTPStatus int    `json:"http_status,omitempty"`
					Error      string `json:"error"`
				}{n, false, code, status, err.Error()})
				out.Write(append(b, '\n'))
				continue
			}
			hint := ""
			if code == "auth" {
				hint = fmt.Sprintf(" (the key for %s was refused; run: harness auth login --name %s)", n, n)
			}
			fmt.Fprintf(out, "%s: error: %v%s\n", n, err, hint)
			continue
		}
		for _, m := range models {
			if !asJSON {
				fmt.Fprintf(out, "%s/%s\n", n, m.ID)
				continue
			}
			b, _ := json.Marshal(struct {
				Provider     string   `json:"provider"`
				Name         string   `json:"name"`
				ContextLimit int      `json:"context_limit,omitempty"`
				Efforts      []string `json:"efforts,omitempty"`
			}{n, m.ID, m.Context, m.Efforts})
			out.Write(append(b, '\n'))
		}
	}
	return 0
}
