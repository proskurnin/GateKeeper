package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Settings is /etc/gatekeeper/settings.json; missing keys keep the defaults.
type Settings struct {
	Listen    string `json:"listen"`
	Port      int    `json:"port"`
	BasePath  string `json:"base_path"`
	Origin    string `json:"origin"`
	Timezone  string `json:"timezone"`
	Protected struct {
		Prefixes []string `json:"prefixes"`
		Groups   []string `json:"groups"`
		Emails   []string `json:"emails"`
	} `json:"protected"`
	Notice string `json:"notice"`
	API    struct {
		Base      string `json:"base"`
		Token     string `json:"token"`
		VerifyTLS bool   `json:"verify_tls"`
	} `json:"api"`
}

type Schedule struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Days    []string `json:"days"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Enabled bool     `json:"enabled"`
	Clients []string `json:"clients"`
	Active  *bool    `json:"active,omitempty"` // only in api/state, never stored
}

// UnmarshalJSON: a schedule without "enabled" is enabled.
func (s *Schedule) UnmarshalJSON(b []byte) error {
	type plain Schedule
	p := plain{Enabled: true}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*s = Schedule(p)
	return nil
}

type Override struct {
	Want  bool   `json:"want"`
	Until *int64 `json:"until"` // nil: until changed by hand
	At    int64  `json:"at"`
}

type Config struct {
	Enabled   bool                 `json:"enabled"`
	Schedules []*Schedule          `json:"schedules"`
	Overrides map[string]*Override `json:"overrides"`
}

type StateEntry struct {
	Applied *bool  `json:"applied,omitempty"`
	At      int64  `json:"at,omitempty"`
	Why     string `json:"why,omitempty"`
	Fail    int    `json:"fail,omitempty"`
}

type Event struct {
	T     int64  `json:"t"`
	Kind  string `json:"kind"`
	Email string `json:"email"`
	Why   string `json:"why"`
	By    string `json:"by"`
}

// App holds the settings and the paths; the data itself lives in files.
type App struct {
	Set  Settings
	Loc  *time.Location
	Base string // base_path with a trailing slash: the cookie path
	Etc  string
	Var  string

	mu       sync.Mutex // config, state and sessions writes; held through a scheduler pass
	eventsMu sync.Mutex
	failsMu  sync.Mutex
	fails    map[string][]time.Time // ip -> failed logins

	client    *http.Client
	now       func() time.Time
	failDelay time.Duration
}

func NewApp(etc, varDir string) (*App, error) {
	s := Settings{Listen: "127.0.0.1", Port: 18790, BasePath: "/", Timezone: "Europe/Moscow"}
	b, err := os.ReadFile(filepath.Join(etc, "settings.json"))
	if err == nil {
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, fmt.Errorf("settings.json: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return nil, fmt.Errorf("timezone %q: %w", s.Timezone, err)
	}
	base := s.BasePath
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return &App{Set: s, Loc: loc, Base: base, Etc: etc, Var: varDir,
		fails: map[string][]time.Time{}, client: panelClient(s.API.VerifyTLS),
		now: time.Now, failDelay: time.Second}, nil
}

// ---------- files ----------

// jload reads JSON into v; a missing file leaves v as it is.
func jload(path string, v any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// jsave writes JSON atomically with mode 0600.
func jsave(path string, v any) error {
	b, err := marshal(v, true)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// marshal is json without HTML escaping (the text is Russian and stays readable).
func marshal(v any, indent bool) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if indent {
		e.SetIndent("", " ")
	}
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (a *App) path(name string) string { return filepath.Join(a.Var, name) }

func (a *App) loadConfig() (*Config, error) {
	c := &Config{}
	if err := jload(a.path("config.json"), c); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if c.Schedules == nil {
		c.Schedules = []*Schedule{}
	}
	if c.Overrides == nil {
		c.Overrides = map[string]*Override{}
	}
	for _, s := range c.Schedules {
		if s.Clients == nil {
			s.Clients = []string{}
		}
	}
	return c, nil
}

func (a *App) saveConfig(c *Config) error { return jsave(a.path("config.json"), c) }

func (a *App) loadState() (map[string]*StateEntry, error) {
	st := map[string]*StateEntry{}
	if err := jload(a.path("state.json"), &st); err != nil {
		return nil, fmt.Errorf("state.json: %w", err)
	}
	for k, v := range st {
		if v == nil {
			st[k] = &StateEntry{}
		}
	}
	return st, nil
}

func (a *App) event(kind, email, why, by string) {
	e := Event{T: a.now().Unix(), Kind: kind, Email: email, Why: why, By: by}
	b, _ := marshal(e, false)
	a.eventsMu.Lock()
	defer a.eventsMu.Unlock()
	if err := os.MkdirAll(a.Var, 0o755); err == nil {
		if f, err := os.OpenFile(a.path("events.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(b, '\n'))
			f.Close()
		}
	}
	fmt.Println(strings.TrimSpace(fmt.Sprintf("%s %s %s %s", kind, email, why, by)))
}

// events returns the last n events, newest first, and keeps the file small.
func (a *App) events(n int) []Event {
	a.eventsMu.Lock()
	defer a.eventsMu.Unlock()
	b, err := os.ReadFile(a.path("events.jsonl"))
	if err != nil {
		return []Event{}
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > 5000 {
		lines = lines[len(lines)-2000:]
		os.WriteFile(a.path("events.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	}
	out := []Event{}
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		var e Event
		if lines[i] != "" && json.Unmarshal([]byte(lines[i]), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}
