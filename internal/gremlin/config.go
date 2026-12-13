package gremlin

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const version = "0.1.0"

type agentConfig struct {
	Command string
	Model   string
	Args    []string
}
type calendarConfig struct {
	Provider        string
	Calendar        string
	ClientID        string
	ClientSecret    string
	Tenant          string
	URL             string
	Username        string
	Password        string
	PasswordEnv     string
	PasswordCommand string
	Email           string
	WriteRunLog     bool
}
type config struct {
	Agent            string
	Keyword          string
	DefaultBudget    float64
	BudgetWindow     usageWindow
	MinBudget        float64
	WeeklyCeiling    float64
	Workdir          string
	PollMinutes      int
	MaxParallelSlots int64
	UsagePollSeconds int
	MaxTaskMinutes   int
	StopAtSlotEnd    bool
	RepeatTasks      bool
	Trusted          []string
	Calendar         calendarConfig
	Agents           map[string]agentConfig
}

// TOML keys are shared with earlier versions of Gremlin.
func defaults() map[string]any {
	return map[string]any{
		"agent": "claude", "keyword": "gremlin", "default_budget_percent": 5.0, "budget_window": string(weeklyWindow),
		"min_task_budget_percent": 1.0, "weekly_ceiling_percent": 100.0, "workdir": "~",
		"poll_interval_minutes": int64(15), "max_parallel_slots": int64(1), "usage_poll_seconds": int64(60), "max_task_minutes": int64(180),
		"stop_at_slot_end": false, "repeat_tasks": false, "trusted_organizers": []any{},
		"calendar": map[string]any{"provider": "", "calendar": "", "client_id": "", "client_secret": "", "tenant": "common", "url": "", "username": "", "password": "", "password_env": "", "password_command": "", "email": "", "write_run_log": true},
		"agents": map[string]any{
			"claude": map[string]any{"command": "claude", "model": "", "args": []any{"--permission-mode", "auto"}},
			"codex":  map[string]any{"command": "codex", "model": "", "args": []any{"--sandbox", "workspace-write", "--skip-git-repo-check"}},
		},
	}
}

func validAgent(name string) bool { return name == "claude" || name == "codex" }
func validProvider(name string) bool {
	switch name {
	case "google", "microsoft", "caldav", "ics":
		return true
	}
	return false
}
func fallback(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
func expandHome(path string) string {
	home, _ := os.UserHomeDir()
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}
func expandDir(path string) string { return os.ExpandEnv(expandHome(fallback(path, "~"))) }
func configDir() string {
	if path := os.Getenv("GREMLIN_HOME"); path != "" {
		return expandHome(path)
	}
	return filepath.Join(expandHome(fallback(os.Getenv("XDG_CONFIG_HOME"), "~/.config")), "gremlin")
}
func stateDir() string {
	if path := os.Getenv("GREMLIN_HOME"); path != "" {
		return filepath.Join(expandHome(path), "state")
	}
	return filepath.Join(expandHome(fallback(os.Getenv("XDG_STATE_HOME"), "~/.local/state")), "gremlin")
}
func configPath() string     { return filepath.Join(configDir(), "config.toml") }
func configLockPath() string { return filepath.Join(configDir(), "config.lock") }
func readTOML(path string, target any) error {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := toml.Unmarshal(body, target); err != nil {
		return fmt.Errorf("%s is not valid TOML: %w", path, err)
	}
	return nil
}
func configData(required bool) (map[string]any, error) {
	if required {
		if _, err := os.Stat(configPath()); errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("gremlin is not set up yet: run `gremlin init`")
		}
	}
	incoming := map[string]any{}
	if err := readTOML(configPath(), &incoming); err != nil {
		return nil, err
	}
	data := defaults()
	if err := mergeSettings(data, incoming, ""); err != nil {
		return nil, err
	}
	return data, nil
}
func asStrings(value any) []string {
	var result []string
	for _, item := range value.([]any) {
		result = append(result, item.(string))
	}
	return result
}
func mergeSettings(base, incoming map[string]any, prefix string) error {
	for key, value := range incoming {
		path := prefix + key
		old, known := base[key]
		if !known {
			return fmt.Errorf("unknown setting %q", path)
		}
		var valid bool
		switch v := old.(type) {
		case map[string]any:
			if items, ok := value.(map[string]any); ok {
				if err := mergeSettings(v, items, path+"."); err != nil {
					return err
				}
				continue
			}
		case string:
			_, valid = value.(string)
		case float64:
			if n, ok := value.(int64); ok {
				value = float64(n)
			}
			_, valid = value.(float64)
		case int64:
			_, valid = value.(int64)
		case bool:
			_, valid = value.(bool)
		case []any:
			if items, ok := value.([]any); ok {
				valid = true
				for _, item := range items {
					if _, ok := item.(string); !ok {
						valid = false
						break
					}
				}
			}
		}
		if !valid {
			return fmt.Errorf("invalid value for %s", path)
		}
		base[key] = value
	}
	return nil
}
func decodeConfig(d map[string]any) (config, error) {
	cal := d["calendar"].(map[string]any)
	s := func(k string) string { return cal[k].(string) }
	c := config{
		Agent: d["agent"].(string), Keyword: d["keyword"].(string), Workdir: d["workdir"].(string),
		DefaultBudget: d["default_budget_percent"].(float64), MinBudget: d["min_task_budget_percent"].(float64),
		WeeklyCeiling: d["weekly_ceiling_percent"].(float64), PollMinutes: int(d["poll_interval_minutes"].(int64)),
		MaxParallelSlots: d["max_parallel_slots"].(int64),
		UsagePollSeconds: int(d["usage_poll_seconds"].(int64)), MaxTaskMinutes: int(d["max_task_minutes"].(int64)),
		StopAtSlotEnd: d["stop_at_slot_end"].(bool), RepeatTasks: d["repeat_tasks"].(bool), Trusted: asStrings(d["trusted_organizers"]),
		Calendar: calendarConfig{
			Provider: s("provider"), Calendar: s("calendar"), ClientID: s("client_id"), ClientSecret: s("client_secret"),
			Tenant: s("tenant"), URL: s("url"), Username: s("username"), Password: s("password"), PasswordEnv: s("password_env"),
			PasswordCommand: s("password_command"), Email: s("email"), WriteRunLog: cal["write_run_log"].(bool),
		}, Agents: map[string]agentConfig{},
	}
	for name, a := range d["agents"].(map[string]any) {
		m := a.(map[string]any)
		c.Agents[name] = agentConfig{m["command"].(string), m["model"].(string), asStrings(m["args"])}
	}
	if !validAgent(c.Agent) {
		return c, fmt.Errorf("agent must be one of claude, codex, got %q", c.Agent)
	}
	if c.Calendar.Provider != "" && !validProvider(c.Calendar.Provider) {
		return c, fmt.Errorf("unknown calendar provider %q", c.Calendar.Provider)
	}
	if strings.TrimSpace(c.Keyword) == "" {
		return c, errors.New("keyword cannot be empty")
	}
	window, err := parseUsageWindow(d["budget_window"].(string))
	if err != nil {
		return c, err
	}
	c.BudgetWindow = window
	for _, key := range []string{"default_budget_percent", "weekly_ceiling_percent"} {
		n := d[key].(float64)
		if !(n > 0 && n <= 100) {
			return c, fmt.Errorf("%s must be between 0 and 100", key)
		}
	}
	if math.IsNaN(c.MinBudget) || math.IsInf(c.MinBudget, 0) || c.MinBudget < 0 {
		return c, errors.New("invalid min_task_budget_percent")
	}
	for _, key := range []string{"poll_interval_minutes", "max_parallel_slots", "usage_poll_seconds", "max_task_minutes"} {
		if d[key].(int64) < 1 {
			return c, fmt.Errorf("%s must be at least 1", key)
		}
	}
	return c, nil
}
func loadConfig(required bool) (config, error) {
	d, err := configData(required)
	if err != nil {
		return config{}, err
	}
	return decodeConfig(d)
}
func writePrivate(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".gremlin-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(body)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func saveTOML(path string, data any) error {
	body, err := toml.Marshal(data)
	if err != nil {
		return err
	}
	return writePrivate(path, body)
}
func saveJSON(path string, data any) error {
	body, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(path, body)
}
func readJSON(path string, data any) error {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(body, data)
}

type task struct {
	ID      string `toml:"id"`
	Prompt  string `toml:"prompt"`
	Workdir string `toml:"workdir,omitempty"`
	Agent   string `toml:"agent,omitempty"`
	Model   string `toml:"model,omitempty"`
}
type taskList struct {
	Tasks []task `toml:"tasks"`
}

func taskPath() string     { return filepath.Join(configDir(), "tasks.toml") }
func taskLockPath() string { return filepath.Join(configDir(), "tasks.lock") }
func loadTasks() (taskList, error) {
	var list taskList
	if err := readTOML(taskPath(), &list); err != nil {
		return list, err
	}
	for _, t := range list.Tasks {
		if t.ID == "" || t.Prompt == "" {
			return list, errors.New("every [[tasks]] entry needs an id and a prompt")
		}
		if t.Agent != "" && !validAgent(t.Agent) {
			return list, fmt.Errorf("unknown task agent %q", t.Agent)
		}
	}
	return list, nil
}
func (list taskList) find(ref string) int {
	index, count := -1, 0
	if ref == "" {
		return -1
	}
	for i, t := range list.Tasks {
		if t.ID == ref {
			return i
		}
		if strings.HasPrefix(t.ID, ref) {
			index, count = i, count+1
		}
	}
	if count == 1 {
		return index
	}
	return -1
}
func (list taskList) newID() (string, error) {
	for {
		var secret [3]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return "", err
		}
		id := hex.EncodeToString(secret[:])
		if list.find(id) < 0 {
			return id, nil
		}
	}
}
