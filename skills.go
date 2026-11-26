package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Skills: directories holding a SKILL.md with a YAML header (name, description), the same format
// jcode and Claude use. Startup reads only each header (bounded); the body is read when the model
// calls the skill tool or the user runs /skills <name>. Locations, later overriding earlier:
//   ~/.config/harness/skills/<name>/SKILL.md
//   <project root>/.harness/skills/<name>/SKILL.md

const (
	skillHeaderMax = 4 << 10
	skillBodyMax   = 64 << 10
	skillDescMax   = 500 // per skill, in the system prompt
)

type Skill struct {
	Name, Desc, Path string
}

var skills []Skill

func projectRoot() string {
	cwd, _ := os.Getwd()
	for d := cwd; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			return cwd
		}
	}
}

func skillDirs(cfg *Config) []string {
	return []string{filepath.Join(cfg.ConfigDir, "skills"), filepath.Join(projectRoot(), ".harness", "skills")}
}

func loadSkills(cfg *Config) {
	byName := map[string]Skill{}
	for _, dir := range skillDirs(cfg) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			path := filepath.Join(dir, e.Name(), "SKILL.md")
			name, desc, err := readSkillHeader(path)
			if err != nil {
				continue
			}
			if name == "" {
				name = e.Name()
			}
			byName[name] = Skill{Name: name, Desc: desc, Path: path}
		}
	}
	skills = skills[:0]
	for _, s := range byName {
		skills = append(skills, s)
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
}

// readSkillHeader parses name and description from the leading "---" block, reading at most 4 KB.
// Supports plain, quoted and folded (>, |) values.
func readSkillHeader(path string) (name, desc string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, skillHeaderMax))
	if !sc.Scan() || strings.TrimSpace(sc.Text()) != "---" {
		return "", "", nil
	}
	var key string
	var block []string
	flush := func() {
		if key == "description" && len(block) > 0 {
			desc = strings.Join(block, " ")
		}
		key, block = "", nil
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "---" {
			break
		}
		if key != "" && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			block = append(block, strings.TrimSpace(line))
			continue
		}
		flush()
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		switch {
		case v == ">" || v == "|" || v == ">-" || v == "|-" || v == "":
			key = k
		case k == "name":
			name = v
		case k == "description":
			desc = v
		}
	}
	flush()
	return name, desc, nil
}

func findSkill(name string) *Skill {
	for i := range skills {
		if strings.EqualFold(skills[i].Name, name) {
			return &skills[i]
		}
	}
	return nil
}

// skillBody returns the SKILL.md text without its header, plus the other files in the skill
// directory so the model can read scripts or references it mentions.
func skillBody(s *Skill) (string, error) {
	f, err := os.Open(s.Path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, skillBodyMax))
	if err != nil {
		return "", err
	}
	text := string(b)
	if strings.HasPrefix(text, "---") {
		if i := strings.Index(text[3:], "\n---"); i >= 0 {
			text = text[3+i+4:]
		}
	}
	var extra []string
	dir := filepath.Dir(s.Path)
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && p != s.Path && len(extra) < 50 {
			extra = append(extra, p)
		}
		return nil
	})
	out := fmt.Sprintf("# Skill: %s\n%s", s.Name, strings.TrimSpace(text))
	if len(extra) > 0 {
		out += "\n\nFiles in this skill (use the read tool when needed):\n" + strings.Join(extra, "\n")
	}
	return out, nil
}

func skillPromptSection() string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n## Skills\nWhen a task matches a skill's description, call the skill tool with its name first and follow the instructions it returns.\n")
	for _, s := range skills {
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, truncate(s.Desc, skillDescMax))
	}
	return b.String()
}

var skillToolSchema = toolSchema("skill", "Load the full instructions of a skill listed in the system prompt.",
	`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)

func runSkillTool(raw json.RawMessage) (string, error) {
	var a struct{ Name string }
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	s := findSkill(a.Name)
	if s == nil {
		names := make([]string, len(skills))
		for i, s := range skills {
			names[i] = s.Name
		}
		return "", fmt.Errorf("no skill %q; available: %s", a.Name, strings.Join(names, ", "))
	}
	return skillBody(s)
}

// useSkill is /skills <name> [task]: puts the skill text straight into the user message,
// saving the model a tool round trip.
func (a *Agent) useSkill(arg string) {
	name, task, _ := strings.Cut(arg, " ")
	s := findSkill(name)
	if s == nil {
		a.ui.Warn("no skill " + name + "; /skills lists them")
		return
	}
	body, err := skillBody(s)
	if err != nil {
		a.ui.Error(err.Error())
		return
	}
	task = strings.TrimSpace(task)
	if task == "" {
		task = "Acknowledge in one line, then follow this skill for the rest of the session."
	}
	a.pendingTurn = body + "\n\nTask: " + task
}

// listSkills is /skills: pick one, then the prompt is prefilled with "/skills <name> " for the task.
func (a *Agent) listSkills() {
	if len(skills) == 0 {
		a.ui.Info("no skills; add folders with a SKILL.md to " + strings.Join(skillDirs(a.cfg), " or "))
		return
	}
	i := selectList(a.ui, "skills", "enter use", len(skills), 0, func(i int) string {
		return fmt.Sprintf("%2d. %-16s %s", i+1, skills[i].Name, skills[i].Desc)
	})
	if i >= 0 {
		a.prefill = "/skills " + skills[i].Name + " "
	}
}

const skillsHelp = `usage:
  harness skills              list skills
  harness skills add <dir>    copy a skill folder (containing SKILL.md) into ~/.config/harness/skills
project skills: <project root>/.harness/skills/<name>/SKILL.md`

func runSkillsCommand(cfg *Config, args []string) int {
	switch {
	case len(args) == 0 || args[0] == "list" || args[0] == "ls":
		loadSkills(cfg)
		if len(skills) == 0 {
			fmt.Println("no skills in " + strings.Join(skillDirs(cfg), " or "))
		}
		for _, s := range skills {
			fmt.Printf("%-16s %s\n%16s %s\n", s.Name, truncate(s.Desc, 100), "", s.Path)
		}
	case args[0] == "add" && len(args) == 2:
		src := filepath.Clean(args[1])
		name, _, err := readSkillHeader(filepath.Join(src, "SKILL.md"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "not a skill folder (no SKILL.md):", src)
			return 1
		}
		if name == "" {
			name = filepath.Base(src)
		}
		dst := filepath.Join(cfg.ConfigDir, "skills", sanitizeName(name))
		if err := copyDir(src, dst, 10<<20); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("added skill", name, "->", dst)
	default:
		fmt.Println(skillsHelp)
		return 2
	}
	return 0
}

// copyDir copies regular files from src into dst (created), refusing more than limit bytes in total.
func copyDir(src, dst string, limit int64) error {
	var total int64
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if total += info.Size(); total > limit {
			return fmt.Errorf("skill folder is larger than %d MB", limit>>20)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, info.Mode().Perm())
	})
}
