package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

var Days = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

const (
	apiCheckEvery = 600 // read the account list this often even when nothing has to be switched
	stallAfter    = 180 // health: the scheduler must have finished a pass within this many seconds
)

// ---------- panel ----------

type PanelClient struct {
	Email   string `json:"email"`
	Enable  bool   `json:"enable"`
	Group   string `json:"group"`
	Comment string `json:"comment"`
	Traffic *struct {
		LastOnline float64 `json:"lastOnline"`
	} `json:"traffic"`
}

func panelClient(verifyTLS bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if !verifyTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // local panel with its own certificate
	}
	return &http.Client{Transport: tr, Timeout: 60 * time.Second}
}

func (a *App) panel(method, path string, body any) (json.RawMessage, error) {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	url := strings.TrimRight(a.Set.API.Base, "/") + "/panel/api/" + path
	var req *http.Request
	var err error
	if rd != nil {
		req, err = http.NewRequest(method, url, rd)
	} else {
		req, err = http.NewRequest(method, url, nil)
	}
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.Set.API.Token)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
	}
	var d struct {
		Success bool            `json:"success"`
		Msg     string          `json:"msg"`
		Obj     json.RawMessage `json:"obj"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !d.Success {
		return nil, fmt.Errorf("%s: %s", path, d.Msg)
	}
	return d.Obj, nil
}

func (a *App) panelClients() ([]PanelClient, error) {
	obj, err := a.panel("GET", "clients/list", nil)
	if err != nil {
		return nil, err
	}
	var cs []PanelClient
	if err := json.Unmarshal(obj, &cs); err != nil {
		return nil, fmt.Errorf("clients/list: %w", err)
	}
	return cs, nil
}

func (a *App) knownClients() (map[string]PanelClient, error) {
	cs, err := a.panelClients()
	if err != nil {
		return nil, err
	}
	m := make(map[string]PanelClient, len(cs))
	for _, c := range cs {
		m[c.Email] = c
	}
	return m, nil
}

func (a *App) setEnabled(email string, enable bool) error {
	path := "clients/bulkDisable"
	if enable {
		path = "clients/bulkEnable"
	}
	if _, err := a.panel("POST", path, map[string][]string{"emails": {email}}); err != nil {
		return err
	}
	kc, err := a.knownClients()
	if err != nil {
		return err
	}
	if c, ok := kc[email]; !ok || c.Enable != enable {
		return errors.New("панель не переключила клиента")
	}
	return nil
}

// isService: accounts that are shown but never switched (settings.protected).
func (a *App) isService(c PanelClient) bool {
	p := a.Set.Protected
	for _, x := range p.Prefixes {
		if strings.HasPrefix(c.Email, x) {
			return true
		}
	}
	return contains(p.Emails, c.Email) || contains(p.Groups, c.Group)
}

// ---------- schedule logic ----------

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func hm(s string) (int, bool) {
	h, m, ok := strings.Cut(s, ":")
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	return hh*60 + mm, ok && err1 == nil && err2 == nil
}

func weekday(t time.Time) int { return (int(t.Weekday()) + 6) % 7 } // Monday = 0

// inWindow: a window across midnight (23:30–07:30) belongs to the day it starts.
func inWindow(s *Schedule, now time.Time) bool {
	mins := now.Hour()*60 + now.Minute()
	today, yday := Days[weekday(now)], Days[(weekday(now)+6)%7]
	days := s.Days
	if len(days) == 0 {
		days = Days
	}
	a, ok1 := hm(s.From)
	b, ok2 := hm(s.To)
	switch {
	case !ok1 || !ok2:
		return false
	case a < b:
		return contains(days, today) && a <= mins && mins < b
	case a > b:
		return (contains(days, today) && mins >= a) || (contains(days, yday) && mins < b)
	}
	return false
}

func sameDate(x, y time.Time) bool {
	return x.Year() == y.Year() && x.YearDay() == y.YearDay()
}

func (a *App) fmtUntil(ts int64, now time.Time) string {
	d := time.Unix(ts, 0).In(a.Loc)
	switch {
	case sameDate(d, now):
		return d.Format("15:04")
	case sameDate(d, now.AddDate(0, 0, 1)):
		return "завтра " + d.Format("15:04")
	}
	return d.Format("02.01 15:04")
}

func boolp(b bool) *bool { return &b }

// wanted: should the account be open (true), closed (false) or is it not managed now (nil).
func (a *App) wanted(cfg *Config, email string, now time.Time) (*bool, string) {
	if ov := cfg.Overrides[email]; ov != nil && (ov.Until == nil || *ov.Until == 0 || *ov.Until > now.Unix()) {
		why := "закрыт вручную"
		if ov.Want {
			why = "открыт вручную"
		}
		if ov.Until != nil && *ov.Until != 0 {
			why += " до " + a.fmtUntil(*ov.Until, now)
		}
		return boolp(ov.Want), why
	}
	if cfg.Enabled {
		for _, s := range cfg.Schedules {
			if s.Enabled && contains(s.Clients, email) && inWindow(s, now) {
				return boolp(false), fmt.Sprintf("«%s» до %s", s.Name, s.To)
			}
		}
	}
	return nil, ""
}

// Tick is one scheduler pass: it calls the panel only for accounts whose state has to change.
func (a *App) Tick(by string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	st, err := a.loadState()
	if err != nil {
		return err
	}
	now := a.now().In(a.Loc)
	var gone []string
	for e, o := range cfg.Overrides {
		if o != nil && o.Until != nil && *o.Until != 0 && *o.Until <= now.Unix() {
			gone = append(gone, e)
		}
	}
	sort.Strings(gone)
	for _, e := range gone {
		delete(cfg.Overrides, e)
		a.event("expired", e, "ручной режим закончился", by)
	}
	if len(gone) > 0 {
		if err := a.saveConfig(cfg); err != nil {
			return err
		}
	}
	set := map[string]bool{}
	for e := range st {
		set[e] = true
	}
	for e := range cfg.Overrides {
		set[e] = true
	}
	for _, s := range cfg.Schedules {
		for _, e := range s.Clients {
			set[e] = true
		}
	}
	emails := make([]string, 0, len(set))
	for e := range set {
		emails = append(emails, e)
	}
	sort.Strings(emails)
	changed := false
	for _, e := range emails {
		want, why := a.wanted(cfg, e, now)
		var applied *bool
		if s := st[e]; s != nil {
			applied = s.Applied
		}
		if want == nil {
			if applied != nil && !*applied {
				want, why = boolp(true), "вне расписания"
			} else {
				if _, ok := st[e]; ok {
					delete(st, e)
					changed = true
				}
				continue
			}
		}
		if applied != nil && *applied == *want {
			continue
		}
		if err := a.setEnabled(e, *want); err != nil {
			s := st[e]
			if s == nil {
				s = &StateEntry{}
				st[e] = s
			}
			s.Fail++
			changed = true
			if n := s.Fail; n == 1 || n == 3 || n == 10 || n%60 == 0 {
				act := "закрыть"
				if *want {
					act = "открыть"
				}
				a.event("error", e, fmt.Sprintf("не удалось %s доступ: %v (попытка %d)", act, err, n), by)
			}
			continue
		}
		st[e] = &StateEntry{Applied: boolp(*want), At: now.Unix(), Why: why}
		changed = true
		kind := "off"
		if *want {
			kind = "on"
		}
		a.event(kind, e, why, by)
	}
	if changed {
		return jsave(a.path("state.json"), st)
	}
	return nil
}

// ---------- health ----------

// HealthRecord is health.json.
type HealthRecord struct {
	Accounts  int      `json:"accounts"`
	Missing   []string `json:"missing"`
	APIT      int64    `json:"api_t"`
	Version   string   `json:"version"`
	TickError string   `json:"tick_error"`
	Failing   []string `json:"failing"`
	T         int64    `json:"t"`
	APIError  string   `json:"api_error"`
}

// checkAPI reads the account list: proves the API answers and finds scheduled accounts it no longer has.
func (a *App) checkAPI() (int, []string, error) {
	kc, err := a.knownClients()
	if err != nil {
		return 0, nil, err
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return 0, nil, err
	}
	missing := []string{}
	seen := map[string]bool{}
	check := func(e string) {
		if _, ok := kc[e]; !ok && !seen[e] {
			missing = append(missing, e)
		}
		seen[e] = true
	}
	for e := range cfg.Overrides {
		check(e)
	}
	for _, s := range cfg.Schedules {
		for _, e := range s.Clients {
			check(e)
		}
	}
	sort.Strings(missing)
	return len(kc), missing, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// heartbeat is one scheduler pass plus the health record.
func (a *App) heartbeat(h HealthRecord) HealthRecord {
	h.Version = Version
	h.TickError = ""
	if err := a.Tick("расписание"); err != nil {
		log.Println("tick:", err)
		h.TickError = clip(err.Error(), 300)
	}
	now := a.now().Unix()
	if h.APIError != "" || now-h.APIT >= apiCheckEvery-5 {
		if n, missing, err := a.checkAPI(); err != nil {
			h.APIError = clip(err.Error(), 300)
		} else {
			h.Accounts, h.Missing, h.APIT, h.APIError = n, missing, now, ""
		}
	}
	h.Failing = []string{}
	if st, err := a.loadState(); err == nil {
		for e, v := range st {
			if v.Fail > 0 {
				h.Failing = append(h.Failing, e)
			}
		}
	}
	sort.Strings(h.Failing)
	if h.Missing == nil {
		h.Missing = []string{}
	}
	h.T = now
	if err := jsave(a.path("health.json"), h); err != nil {
		log.Println("health.json:", err)
	}
	return h
}

// Scheduler runs a pass two seconds after every minute, forever.
func (a *App) Scheduler() {
	var old HealthRecord
	jload(a.path("health.json"), &old)
	h := HealthRecord{APIT: old.APIT, Accounts: old.Accounts, Missing: old.Missing}
	for {
		h = a.heartbeat(h)
		now := float64(a.now().UnixNano()) / 1e9
		wait := 60 - mod(now, 60) + 2
		time.Sleep(time.Duration(wait * float64(time.Second)))
	}
}

func mod(x, y float64) float64 { return x - y*float64(int64(x/y)) }

// Health is a read-only summary of health.json for monitoring.
func (a *App) Health(now int64) map[string]any {
	h := map[string]any{}
	problems := []string{}
	if err := jload(a.path("health.json"), &h); err != nil {
		problems = append(problems, "health.json: "+err.Error())
	}
	num := func(k string, def int64) int64 {
		if f, ok := h[k].(float64); ok {
			return int64(f)
		}
		return def
	}
	str := func(k string) string { s, _ := h[k].(string); return s }
	list := func(k string) []string {
		var out []string
		if l, ok := h[k].([]any); ok {
			for _, x := range l {
				out = append(out, fmt.Sprint(x))
			}
		}
		return out
	}
	if len(h) == 0 {
		if len(problems) == 0 {
			problems = append(problems, "scheduler has not run yet")
		}
	} else {
		if age := now - num("t", 0); age > stallAfter {
			problems = append(problems, fmt.Sprintf("scheduler stalled: last pass %d s ago", age))
		}
		if e := str("tick_error"); e != "" {
			problems = append(problems, "scheduler error: "+e)
		}
		if e := str("api_error"); e != "" {
			problems = append(problems, "API error: "+e)
		} else if d := now - num("api_t", 0); d > 3*apiCheckEvery {
			problems = append(problems, fmt.Sprintf("API not checked for %d s", d))
		}
		if l := list("failing"); len(l) > 0 {
			problems = append(problems, "cannot switch: "+strings.Join(l, ", "))
		}
		if l := list("missing"); len(l) > 0 {
			problems = append(problems, "scheduled but unknown to the API: "+strings.Join(l, ", "))
		}
		if v := str("version"); v != Version {
			problems = append(problems, fmt.Sprintf("running %s, installed %s: restart the service", v, Version))
		}
	}
	h["ok"] = len(problems) == 0
	h["problems"] = problems
	h["age"] = now - num("t", now)
	return h
}
