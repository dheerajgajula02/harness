package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Settings are user preferences changed through /config, stored in ~/.config/harness/config.json.
// Credentials stay in auth.json.
type Settings struct {
	Model        string            `json:"model,omitempty"` // provider/model used on every start
	ShowThinking bool              `json:"show_thinking,omitempty"`
	Steer        bool              `json:"steer,omitempty"`         // Enter during a turn steers instead of queueing
	PlainText    bool              `json:"plain_text,omitempty"`    // show replies as raw text, not rendered markdown
	Effort       map[string]string `json:"effort,omitempty"`        // provider/model -> reasoning effort
	ContextLimit int               `json:"context_limit,omitempty"` // tokens; compacts 10% before (0 = 200k)
	SearxngURL   string            `json:"searxng_url,omitempty"`   // enables the websearch tool
}

// effort is the saved reasoning effort for the active model ("" = let the model decide).
func (cfg *Config) effort() string {
	switch cfg.effortFlag {
	case "":
		return cfg.Settings.Effort[cfg.modelRef()]
	case "default":
		return ""
	}
	return cfg.effortFlag
}

func (cfg *Config) setEffort(level string) {
	cfg.effortFlag = "" // chosen now: --effort no longer applies
	if level == "" {
		delete(cfg.Settings.Effort, cfg.modelRef())
		return
	}
	if cfg.Settings.Effort == nil {
		cfg.Settings.Effort = map[string]string{}
	}
	cfg.Settings.Effort[cfg.modelRef()] = level
}

// Model lists are fetched on demand, once per run per endpoint, and shared by /models, /effort
// and /config. Keyed by base URL and key (a key may see different models); editing a provider
// drops its entry.
var modelInfoCache = map[string][]ModelInfo{}

func modelCacheKey(baseURL, key string) string { return baseURL + "\n" + key }

func providerModels(baseURL, key string) ([]ModelInfo, error) {
	if infos, ok := modelInfoCache[modelCacheKey(baseURL, key)]; ok {
		return infos, nil
	}
	infos, err := fetchModelInfo(baseURL, key)
	if err != nil {
		return nil, err
	}
	modelInfoCache[modelCacheKey(baseURL, key)] = infos
	return infos, nil
}

// modelInfo returns what the active provider reports for the active model.
func (cfg *Config) modelInfo() (ModelInfo, error) {
	infos, err := providerModels(cfg.BaseURL, cfg.APIKey)
	if err != nil {
		return ModelInfo{}, err
	}
	for _, m := range infos {
		if m.ID == cfg.Model {
			return m, nil
		}
	}
	return ModelInfo{}, fmt.Errorf("%s is not in the provider's model list", cfg.Model)
}

// chooseEffort is /effort: with a level, sets it directly; without, shows a picker of the
// levels the active model supports. Saved per model, so switching models keeps each one's level.
func (a *Agent) chooseEffort(arg string) {
	info, err := a.cfg.modelInfo()
	if err != nil {
		a.ui.Warn("can't read effort levels: " + err.Error())
		return
	}
	ref := a.cfg.modelRef()
	if len(info.Efforts) == 0 {
		a.ui.Info(ref + " has no reasoning effort setting")
		return
	}
	options := append([]string{""}, info.Efforts...)
	label := func(l string) string {
		if l == "" {
			return "default (model decides)"
		}
		return l
	}
	choice := -1
	if arg != "" {
		for i, o := range options {
			if o == arg || (arg == "default" && o == "") {
				choice = i
			}
		}
		if choice < 0 {
			a.ui.Warn(fmt.Sprintf("%s supports: %s", ref, strings.Join(info.Efforts, ", ")))
			return
		}
	} else {
		cur, start := a.cfg.effort(), 0
		for i, o := range options {
			if o == cur {
				start = i
			}
		}
		choice = selectList(a.ui, "reasoning effort for "+ref, "enter select", len(options), start, func(i int) string {
			mark := " "
			if options[i] == cur {
				mark = "*"
			}
			return fmt.Sprintf("%s%2d. %s", mark, i+1, label(options[i]))
		})
		if choice < 0 {
			return
		}
	}
	a.cfg.setEffort(options[choice])
	a.saveSettings("reasoning effort for " + ref + ": " + label(options[choice]))
}

func effortLabel(cfg *Config) string {
	if e := cfg.effort(); e != "" {
		return e
	}
	return "default"
}

func settingsPath(cfg *Config) string { return filepath.Join(cfg.ConfigDir, "config.json") }

func loadSettings(cfg *Config) {
	if b, err := os.ReadFile(settingsPath(cfg)); err == nil {
		json.Unmarshal(b, &cfg.Settings)
	}
}

func saveSettings(cfg *Config) error {
	if err := os.MkdirAll(cfg.ConfigDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg.Settings, "", "  ")
	if err != nil {
		return err
	}
	tmp := settingsPath(cfg) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, settingsPath(cfg))
}

// defaultModelRef is the model a fresh start uses (ignoring -m and HARNESS_MODEL).
func (cfg *Config) defaultModelRef() string {
	if cfg.Settings.Model != "" {
		return cfg.Settings.Model
	}
	if p, ok := cfg.Auth.Providers[cfg.Auth.Default]; ok {
		return cfg.Auth.Default + "/" + p.Model
	}
	return cfg.modelRef()
}

// busyLabel describes what Enter does while the model works.
func busyLabel(steer bool) string {
	if steer {
		return "steer (sent after the current tool call; Alt+Enter queues)"
	}
	return "queue (sent when the turn ends; Alt+Enter steers)"
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// configMenu is /config: a list of settings; enter changes the selected one. Changes save immediately.
func (a *Agent) configMenu() {
	sel := 0
	for {
		items := [][2]string{
			{"Default model", a.cfg.defaultModelRef()},
			{"Providers", providersSummary(a.cfg)},
			{"Reasoning effort", effortLabel(a.cfg) + "  (for " + a.cfg.modelRef() + ")"},
			{"Show reasoning", onOff(a.ui.showThink)},
			{"While it works", busyLabel(a.cfg.Settings.Steer)},
			{"Markdown output", onOff(a.ui.markdown) + "  (render replies: headings, lists, tables, code)"},
			{"Context limit", a.contextLabel()},
		}
		i := selectList(a.ui, "configuration", "enter change", len(items), sel,
			func(i int) string { return fmt.Sprintf("%2d. %-15s %s", i+1, items[i][0], items[i][1]) })
		if i < 0 {
			return
		}
		sel = i
		switch i {
		case 0:
			a.chooseDefaultModel()
		case 1:
			a.providersMenu()
		case 2:
			a.chooseEffort("")
		case 3:
			a.ui.showThink = !a.ui.showThink
			a.cfg.Settings.ShowThinking = a.ui.showThink
			a.saveSettings("show reasoning: " + onOff(a.ui.showThink))
		case 4:
			a.cfg.Settings.Steer = !a.cfg.Settings.Steer
			if a.ed != nil {
				a.ed.steerDefault = a.cfg.Settings.Steer
			}
			a.saveSettings("while the model works, Enter: " + busyLabel(a.cfg.Settings.Steer))
		case 5:
			a.ui.markdown = !a.ui.markdown
			a.cfg.Settings.PlainText = !a.ui.markdown
			a.saveSettings("markdown output: " + onOff(a.ui.markdown))
		case 6:
			a.chooseContextLimit()
		}
	}
}

// contextLabel describes the context limit for /config.
func (a *Agent) contextLabel() string {
	set, lim := a.cfg.Settings.contextLimit(), a.ctxLimit()
	s := fmt.Sprintf("%s tokens  (compacts at %s)", kTok(set), kTok(set/10*9))
	if lim < set {
		s = fmt.Sprintf("%s tokens  (%s takes %s: compacts at %s)", kTok(set), a.cfg.Model, kTok(lim), kTok(lim/10*9))
	}
	return s
}

// chooseContextLimit picks the context limit: 100k steps up to 1M, only those the active model
// takes (its maximum comes from the provider's model list).
func (a *Agent) chooseContextLimit() {
	if _, cached := modelInfoCache[modelCacheKey(a.cfg.BaseURL, a.cfg.APIKey)]; !cached {
		a.ui.Info("loading models...")
	}
	modelMax := 0
	if info, err := a.cfg.modelInfo(); err == nil {
		modelMax = info.Context
	}
	var options []int
	for v := ctxStep; v <= ctxMax; v += ctxStep {
		if modelMax == 0 || v <= modelMax {
			options = append(options, v)
		}
	}
	title := "context limit (compacts 10% before it)"
	if modelMax > 0 {
		title += " | " + a.cfg.Model + " takes up to " + kTok(modelMax)
	}
	if len(options) == 0 { // the model takes less than 100k: its own maximum is used anyway
		options = []int{ctxStep}
		title += "; it uses that"
	}
	cur, start := a.cfg.Settings.contextLimit(), 0
	for i, v := range options {
		if v == cur {
			start = i
		}
	}
	i := selectList(a.ui, title, "enter select", len(options), start, func(i int) string {
		mark := " "
		if options[i] == cur {
			mark = "*"
		}
		return fmt.Sprintf("%s%2d. %-5s (compacts at %s)", mark, i+1, kTok(options[i]), kTok(options[i]/10*9))
	})
	if i < 0 {
		return
	}
	a.cfg.Settings.ContextLimit = options[i]
	if modelMax > 0 {
		c := a.ctx()
		c.looked, c.cap = true, modelMax
	}
	lim := a.ctxLimit()
	a.saveSettings(fmt.Sprintf("context limit: %s tokens (compacts at %s)", kTok(lim), kTok(lim/10*9)))
}

func (a *Agent) saveSettings(msg string) {
	if err := saveSettings(a.cfg); err != nil {
		a.ui.Error("saving config: " + err.Error())
		return
	}
	a.ui.Info(msg)
}

// pickModel shows every saved provider's models in one list (fetched on first use) and returns
// the chosen provider/model, or "" if cancelled.
func (a *Agent) pickModel(title, cur string) string { return a.pickModelFrom(title, cur, nil) }

// pickModelFrom is pickModel limited to the given providers (nil = all saved ones).
func (a *Agent) pickModelFrom(title, cur string, names []string) string {
	if names == nil {
		names = a.cfg.providerNames()
	}
	if len(names) == 0 {
		a.ui.Warn("no saved providers; add one in /providers")
		return ""
	}
	type entry struct {
		ref     string
		efforts []string
	}
	var list []entry
	for _, n := range names {
		p := a.cfg.Auth.Providers[n]
		if _, cached := modelInfoCache[modelCacheKey(p.BaseURL, p.APIKey)]; !cached {
			a.ui.Info("loading models from " + n + "...")
		}
		infos, err := providerModels(p.BaseURL, p.APIKey)
		if err != nil {
			a.ui.Warn(n + ": " + err.Error())
			continue
		}
		for _, m := range infos {
			list = append(list, entry{n + "/" + m.ID, m.Efforts})
		}
	}
	if len(list) == 0 {
		return ""
	}
	start := 0
	for i, e := range list {
		if e.ref == cur {
			start = i
		}
	}
	i := selectList(a.ui, title, "enter select", len(list), start, func(i int) string {
		mark := " "
		if list[i].ref == cur {
			mark = "*"
		}
		line := fmt.Sprintf("%s%3d. %-40s", mark, i+1, list[i].ref)
		if len(list[i].efforts) > 0 {
			line += " effort: " + strings.Join(list[i].efforts, "/")
		}
		return line
	})
	if i < 0 {
		return ""
	}
	return list[i].ref
}

// chooseModel is /models (and /model without a name): pick a model for this session.
func (a *Agent) chooseModel() {
	ref := a.pickModel("models | now "+a.cfg.modelRef()+", effort "+effortLabel(a.cfg), a.cfg.modelRef())
	if ref == "" {
		return
	}
	a.cfg.setModel(ref)
	a.session.Meta.Model = a.cfg.modelRef()
	a.ui.Info("model: " + a.cfg.modelRef() + " (effort " + effortLabel(a.cfg) + "; /config sets the default for new starts)")
}

// chooseDefaultModel is the /config entry: the pick becomes active now and on every start.
func (a *Agent) chooseDefaultModel() {
	ref := a.pickModel("default model", a.cfg.defaultModelRef())
	if ref == "" {
		return
	}
	a.cfg.Settings.Model = ref
	a.cfg.setModel(ref)
	a.session.Meta.Model = a.cfg.modelRef()
	a.saveSettings("default model: " + ref + " (active now and on every start)")
}
