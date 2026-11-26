package main

import (
	"fmt"
	"strings"
)

// Providers screen (/providers, also in /config): saved OpenAI-compatible endpoints in auth.json.
// Nothing here runs until opened; a new provider's key is checked against its /models endpoint.

func providersSummary(cfg *Config) string {
	n := len(cfg.Auth.Providers)
	if n == 0 {
		return "none (add one)"
	}
	s := fmt.Sprintf("%d saved", n)
	if cfg.Auth.Default != "" {
		s += ", default " + cfg.Auth.Default
	}
	return s
}

func (a *Agent) providersMenu() {
	sel := 0
	for {
		names := a.cfg.providerNames()
		i := selectList(a.ui, "providers (* default)", "enter open", len(names)+1, sel, func(i int) string {
			if i == len(names) {
				return "  + add a provider (OpenAI-compatible base URL and API key)"
			}
			p := a.cfg.Auth.Providers[names[i]]
			mark, note := " ", ""
			if names[i] == a.cfg.Auth.Default {
				mark = "*"
			}
			if names[i] == a.cfg.Provider {
				note = "  [in use]"
			}
			return fmt.Sprintf("%s %-14s %-38s key %-11s %s%s", mark, names[i], p.BaseURL, mask(p.APIKey), p.Model, note)
		})
		if i < 0 {
			return
		}
		sel = i
		if i == len(names) {
			a.editProvider("")
			continue
		}
		a.providerActions(names[i])
	}
}

func (a *Agent) providerActions(name string) {
	actions := []string{"use it now (pick a model)", "make it the default", "edit base URL / API key", "remove"}
	i := selectList(a.ui, "provider "+name, "enter choose", len(actions), 0,
		func(i int) string { return "  " + actions[i] })
	switch i {
	case 0:
		if ref := a.pickModelFrom("models from "+name, a.cfg.modelRef(), []string{name}); ref != "" {
			a.cfg.setModel(ref)
			a.session.Meta.Model = a.cfg.modelRef()
			a.ui.Info("model: " + a.cfg.modelRef() + " (this session)")
		}
	case 1:
		a.makeDefaultProvider(name)
	case 2:
		a.editProvider(name)
	case 3:
		a.removeProvider(name)
	}
}

func validProviderName(n string) bool {
	if n == "" || len(n) > 40 {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// editProvider adds a provider (name "") or changes an existing one's URL and key.
func (a *Agent) editProvider(name string) {
	ed := a.ed
	if ed == nil {
		ed = newEditor(a.ui)
	}
	cancelled := func() { a.ui.Info("cancelled; nothing saved") }
	if name == "" {
		a.ui.Info("new provider (empty field or Ctrl-C cancels)")
		for {
			n, err := ed.readField("name: ", "", false)
			if err != nil || n == "" {
				cancelled()
				return
			}
			if validProviderName(n) {
				name = n
				break
			}
			a.ui.Warn("use letters, digits, - _ . (no spaces or /)")
		}
		if _, ok := a.cfg.Auth.Providers[name]; ok {
			a.ui.Info(name + " exists; this updates it")
		}
	}
	old := a.cfg.Auth.Providers[name]
	url, err := ed.readField("base URL: ", old.BaseURL, false)
	if err != nil || url == "" {
		cancelled()
		return
	}
	keyLabel := "API key: "
	if old.APIKey != "" {
		keyLabel = "API key (empty keeps " + mask(old.APIKey) + "): "
	}
	key, err := ed.readField(keyLabel, "", true)
	if err != nil {
		cancelled()
		return
	}
	if key == "" {
		key = old.APIKey
	}
	if key == "" {
		a.ui.Warn("an API key is required")
		return
	}

	a.ui.Info("checking " + url + " ...")
	url2, models, err := verifyEndpoint(url, key)
	if err != nil {
		a.ui.Warn("check failed: " + err.Error())
		opts := []string{"cancel", "save anyway"}
		if selectList(a.ui, "the endpoint did not answer /models", "enter choose", 2, 0,
			func(i int) string { return "  " + opts[i] }) != 1 {
			cancelled()
			return
		}
		url2 = strings.TrimRight(url, "/")
	} else {
		a.ui.Info(fmt.Sprintf("ok, %d models", len(models)))
	}

	model := old.Model
	if len(models) > 0 {
		start := -1 // the provider's saved model, else the model in use now, else the first
		for i, m := range models {
			if m == old.Model || start < 0 && m == a.cfg.Model {
				start = i
			}
		}
		start = max(start, 0)
		i := selectList(a.ui, "default model for "+name, "enter select", len(models), start,
			func(i int) string { return fmt.Sprintf("%3d. %s", i+1, models[i]) })
		if i < 0 {
			cancelled()
			return
		}
		model = models[i]
	} else if model, err = ed.readField("default model: ", old.Model, false); err != nil || model == "" {
		cancelled()
		return
	}

	delete(modelInfoCache, modelCacheKey(old.BaseURL, old.APIKey))
	delete(modelInfoCache, modelCacheKey(url2, key))
	a.cfg.Auth.Providers[name] = Provider{BaseURL: url2, APIKey: key, Model: model, CacheMarkers: old.CacheMarkers}
	if a.cfg.Auth.Default == "" {
		a.cfg.Auth.Default = name
	}
	if err := saveAuth(a.cfg); err != nil {
		a.ui.Error("saving: " + err.Error())
		return
	}
	if a.cfg.Provider == name { // in use: later requests go to the new URL/key
		a.cfg.BaseURL, a.cfg.APIKey = url2, key
	}
	a.ui.Info(fmt.Sprintf("saved %s (%s, model %s, key %s)", name, url2, model, mask(key)))
	if a.cfg.Provider != name {
		opts := []string{"switch to " + name + "/" + model + " now", "not now"}
		if selectList(a.ui, "use it?", "enter choose", 2, 0, func(i int) string { return "  " + opts[i] }) == 0 {
			a.cfg.setModel(name + "/" + model)
			a.session.Meta.Model = a.cfg.modelRef()
			a.ui.Info("model: " + a.cfg.modelRef() + " (this session; make it the default in /providers or /config)")
		}
	}
}

func (a *Agent) makeDefaultProvider(name string) {
	a.cfg.Auth.Default = name
	if err := saveAuth(a.cfg); err != nil {
		a.ui.Error("saving: " + err.Error())
		return
	}
	// The /config default model wins over the default provider, so point it here too.
	if m := a.cfg.Settings.Model; m != "" && !strings.HasPrefix(m, name+"/") {
		a.cfg.Settings.Model = name + "/" + a.cfg.Auth.Providers[name].Model
		saveSettings(a.cfg)
	}
	a.ui.Info("default provider: " + name + " (new starts use " + a.cfg.defaultModelRef() + ")")
}

func (a *Agent) removeProvider(name string) {
	opts := []string{"cancel", "remove " + name + " and its key"}
	if selectList(a.ui, "remove "+name+"?", "enter choose", 2, 0, func(i int) string { return "  " + opts[i] }) != 1 {
		return
	}
	p := a.cfg.Auth.Providers[name]
	delete(modelInfoCache, modelCacheKey(p.BaseURL, p.APIKey))
	delete(a.cfg.Auth.Providers, name)
	if a.cfg.Auth.Default == name {
		a.cfg.Auth.Default = ""
		if names := a.cfg.providerNames(); len(names) > 0 {
			a.cfg.Auth.Default = names[0]
		}
	}
	if err := saveAuth(a.cfg); err != nil {
		a.ui.Error("saving: " + err.Error())
		return
	}
	if strings.HasPrefix(a.cfg.Settings.Model, name+"/") {
		a.cfg.Settings.Model = ""
		saveSettings(a.cfg)
	}
	msg := "removed " + name
	if a.cfg.Provider == name {
		msg += "; this session keeps using it until you switch (/models)"
	}
	a.ui.Info(msg)
}
