package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/scrypt"
)

//go:embed index.html app.js app.css releases.json
var static embed.FS

const sessionTTL = 30 * 86400

var staticFiles = map[string][2]string{
	"":              {"index.html", "text/html; charset=utf-8"},
	"app.js":        {"app.js", "application/javascript; charset=utf-8"},
	"app.css":       {"app.css", "text/css; charset=utf-8"},
	"releases.json": {"releases.json", "application/json; charset=utf-8"},
}

var timeRE = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// Bad is a user error: answered with 400 and its text.
type Bad string

func (b Bad) Error() string { return string(b) }

// ---------- auth ----------

// hashPw is scrypt with the parameters of the first (Python) version, so old hashes stay valid.
// scrypt takes 32 MB for a moment: give it back to the system right away.
func hashPw(pw string, salt []byte) (string, error) {
	k, err := scrypt.Key([]byte(pw), salt, 1<<15, 8, 1, 64)
	debug.FreeOSMemory()
	return hex.EncodeToString(k), err
}

type authFile struct {
	Salt string `json:"salt"`
	Hash string `json:"hash"`
}

func (a *App) checkPw(pw string) bool {
	var f authFile
	if err := jload(filepath.Join(a.Etc, "auth.json"), &f); err != nil || f.Hash == "" || pw == "" {
		return false
	}
	salt, err := hex.DecodeString(f.Salt)
	if err != nil {
		return false
	}
	h, err := hashPw(pw, salt)
	return err == nil && subtle.ConstantTimeCompare([]byte(h), []byte(f.Hash)) == 1
}

// SetPassword stores a new password hash and logs everybody out.
func (a *App) SetPassword(pw string) error {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	h, err := hashPw(pw, salt)
	if err != nil {
		return err
	}
	if err := jsave(filepath.Join(a.Etc, "auth.json"), authFile{Salt: hex.EncodeToString(salt), Hash: h}); err != nil {
		return err
	}
	return jsave(a.path("sessions.json"), map[string]float64{})
}

func (a *App) lockedOut(ip string) bool {
	a.failsMu.Lock()
	defer a.failsMu.Unlock()
	now, total := a.now(), 0
	for k, ts := range a.fails {
		keep := ts[:0]
		for _, t := range ts {
			if now.Sub(t) < 15*time.Minute {
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			delete(a.fails, k)
		} else {
			a.fails[k] = keep
			total += len(keep)
		}
	}
	return len(a.fails[ip]) >= 5 || total >= 30
}

func (a *App) loginFailed(ip string, ok bool) {
	a.failsMu.Lock()
	defer a.failsMu.Unlock()
	if ok {
		delete(a.fails, ip)
	} else {
		a.fails[ip] = append(a.fails[ip], a.now())
	}
}

func tokenHash(tok string) string {
	s := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(s[:])
}

func (a *App) sessions() map[string]float64 {
	s := map[string]float64{}
	jload(a.path("sessions.json"), &s)
	now := float64(a.now().UnixNano()) / 1e9
	for k, v := range s {
		if v <= now {
			delete(s, k)
		}
	}
	return s
}

func (a *App) newSession() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions()
	s[tokenHash(tok)] = float64(a.now().UnixNano())/1e9 + sessionTTL
	return tok, jsave(a.path("sessions.json"), s)
}

func (a *App) validSession(tok string) bool {
	if tok == "" {
		return false
	}
	_, ok := a.sessions()[tokenHash(tok)]
	return ok
}

func (a *App) dropSession(tok string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions()
	delete(s, tokenHash(tok))
	jsave(a.path("sessions.json"), s)
}

// ---------- request values (the page sends JSON objects) ----------

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func strList(v any) []string {
	l, _ := v.([]any)
	out := []string{}
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func number(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return float64(n), err
	}
	return 0, fmt.Errorf("not a number: %v", v)
}

// ---------- API ----------

type clientOut struct {
	Email      string    `json:"email"`
	Group      string    `json:"group"`
	Comment    string    `json:"comment"`
	Enable     bool      `json:"enable"`
	Service    bool      `json:"service"`
	LastOnline int64     `json:"lastOnline"`
	Want       *bool     `json:"want"`
	Why        string    `json:"why"`
	Override   *Override `json:"override"`
	Applied    *bool     `json:"applied"`
	Fail       int       `json:"fail"`
	Schedules  []string  `json:"schedules"`
}

type stateOut struct {
	Version   string      `json:"version"`
	Notice    string      `json:"notice"`
	Now       int64       `json:"now"`
	Enabled   bool        `json:"enabled"`
	Schedules []*Schedule `json:"schedules"`
	Clients   []clientOut `json:"clients"`
	Events    []Event     `json:"events"`
}

func (a *App) apiState() (*stateOut, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	st, err := a.loadState()
	if err != nil {
		return nil, err
	}
	now := a.now().In(a.Loc)
	cs, err := a.panelClients()
	if err != nil {
		return nil, err
	}
	out := &stateOut{Version: Version, Notice: a.Set.Notice, Now: now.Unix(), Enabled: cfg.Enabled,
		Schedules: cfg.Schedules, Clients: []clientOut{}, Events: a.events(80)}
	for _, c := range cs {
		want, why := a.wanted(cfg, c.Email, now)
		co := clientOut{Email: c.Email, Group: c.Group, Comment: c.Comment, Enable: c.Enable,
			Service: a.isService(c), Want: want, Why: why, Override: cfg.Overrides[c.Email], Schedules: []string{}}
		if c.Traffic != nil {
			co.LastOnline = int64(c.Traffic.LastOnline / 1000)
		}
		if s := st[c.Email]; s != nil {
			co.Applied, co.Fail = s.Applied, s.Fail
		}
		for _, s := range cfg.Schedules {
			if contains(s.Clients, c.Email) {
				co.Schedules = append(co.Schedules, s.ID)
			}
		}
		out.Clients = append(out.Clients, co)
	}
	for _, s := range cfg.Schedules {
		s.Active = boolp(cfg.Enabled && s.Enabled && inWindow(s, now))
	}
	return out, nil
}

// change runs f on the config under the lock, saves it, then makes a scheduler pass.
func (a *App) change(f func(cfg *Config) error) error {
	err := func() error {
		a.mu.Lock()
		defer a.mu.Unlock()
		cfg, err := a.loadConfig()
		if err != nil {
			return err
		}
		if err := f(cfg); err != nil {
			return err
		}
		return a.saveConfig(cfg)
	}()
	if err != nil {
		return err
	}
	return a.Tick("страница")
}

func (a *App) apiSettings(b map[string]any) error {
	return a.change(func(cfg *Config) error {
		cfg.Enabled = truthy(b["enabled"])
		why := "расписания выключены"
		if cfg.Enabled {
			why = "расписания включены"
		}
		a.event("settings", "", why, "страница")
		return nil
	})
}

func (a *App) apiSchedule(b map[string]any) error {
	name := clip(strings.TrimSpace(str(b["name"])), 40)
	if name == "" {
		return Bad("Нужно название")
	}
	from, to := str(b["from"]), str(b["to"])
	if !timeRE.MatchString(from) || !timeRE.MatchString(to) || from == to {
		return Bad("Время в формате ЧЧ:ММ, начало и конец разные")
	}
	asked := strList(b["days"])
	days := []string{}
	for _, d := range Days {
		if contains(asked, d) {
			days = append(days, d)
		}
	}
	if len(days) == 0 {
		return Bad("Выберите хотя бы один день")
	}
	kc, err := a.knownClients()
	if err != nil {
		return err
	}
	clients := []string{}
	list, _ := b["clients"].([]any)
	for _, x := range list {
		e, _ := x.(string)
		c, ok := kc[e]
		if !ok {
			return Bad("Нет такого клиента: " + str(x))
		}
		if a.isService(c) {
			return Bad(e + " — служебный клиент, его не трогаем")
		}
		if !contains(clients, e) {
			clients = append(clients, e)
		}
	}
	enabled := true
	if v, ok := b["enabled"]; ok {
		enabled = truthy(v)
	}
	return a.change(func(cfg *Config) error {
		var s *Schedule
		if truthy(b["id"]) {
			id, _ := b["id"].(string)
			for _, x := range cfg.Schedules {
				if x.ID == id {
					s = x
				}
			}
			if s == nil {
				return Bad("Расписание не найдено")
			}
		} else {
			s = &Schedule{ID: randomHex(4)}
			cfg.Schedules = append(cfg.Schedules, s)
		}
		s.Name, s.Days, s.From, s.To, s.Enabled, s.Clients = name, days, from, to, enabled, clients
		a.event("edit", "", fmt.Sprintf("расписание «%s» сохранено", name), "страница")
		return nil
	})
}

func (a *App) apiScheduleDelete(b map[string]any) error {
	return a.change(func(cfg *Config) error {
		id, _ := b["id"].(string)
		for i, s := range cfg.Schedules {
			if id != "" && s.ID == id {
				cfg.Schedules = append(cfg.Schedules[:i], cfg.Schedules[i+1:]...)
				a.event("edit", "", fmt.Sprintf("расписание «%s» удалено", s.Name), "страница")
				return nil
			}
		}
		return Bad("Расписание не найдено")
	})
}

func (a *App) apiOverride(b map[string]any) error {
	e, _ := b["email"].(string)
	kc, err := a.knownClients()
	if err != nil {
		return err
	}
	c, ok := kc[e]
	if !ok {
		return Bad("Нет такого клиента")
	}
	if a.isService(c) {
		return Bad("Служебный клиент, его не трогаем")
	}
	return a.change(func(cfg *Config) error {
		var why string
		if b["want"] == nil {
			delete(cfg.Overrides, e)
			why = "вернули к расписанию"
		} else {
			want := truthy(b["want"])
			var until *int64
			now := a.now().In(a.Loc)
			if truthy(b["until"]) { // "HH:MM", the next time it comes
				u := str(b["until"])
				if !timeRE.MatchString(u) {
					return Bad("Время в формате ЧЧ:ММ")
				}
				m, _ := hm(u)
				d := time.Date(now.Year(), now.Month(), now.Day(), m/60, m%60, 0, 0, a.Loc)
				if !d.After(now) {
					d = time.Date(now.Year(), now.Month(), now.Day()+1, m/60, m%60, 0, 0, a.Loc)
				}
				t := d.Unix()
				until = &t
			} else if truthy(b["minutes"]) {
				mins, err := number(b["minutes"])
				if err != nil {
					return err
				}
				mins = math.Trunc(math.Max(1, math.Min(mins, 7*1440)))
				t := now.Unix() + int64(mins)*60
				until = &t
			}
			cfg.Overrides[e] = &Override{Want: want, Until: until, At: now.Unix()}
			why = "закрыть вручную"
			if want {
				why = "открыть вручную"
			}
		}
		a.event("manual", e, why, "страница")
		return nil
	})
}

// ---------- HTTP ----------

func (a *App) send(w http.ResponseWriter, code int, body any, ctype string, cookie string) {
	var b []byte
	switch x := body.(type) {
	case []byte:
		b = x
	default:
		b, _ = marshal(body, false)
		ctype = "application/json; charset=utf-8"
	}
	h := w.Header()
	h.Set("Server", "gatekeeper")
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	if cookie != "" {
		h.Set("Set-Cookie", cookie)
	}
	w.WriteHeader(code)
	w.Write(b)
}

func (a *App) jsonErr(w http.ResponseWriter, code int, msg string) {
	a.send(w, code, map[string]string{"error": msg}, "", "")
}

func (a *App) cookieFor(tok string, maxAge int) string {
	return fmt.Sprintf("gk=%s; Path=%s; Max-Age=%d; HttpOnly; Secure; SameSite=Strict", tok, a.Base, maxAge)
}

func clientIP(r *http.Request) string {
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func sessionCookie(r *http.Request) string {
	if c, err := r.Cookie("gk"); err == nil {
		return c.Value
	}
	return ""
}

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimLeft(r.URL.Path, "/")
	switch r.Method {
	case http.MethodGet:
		a.get(w, r, p)
	case http.MethodPost:
		a.post(w, r, p)
	default:
		a.jsonErr(w, http.StatusNotImplemented, "unsupported method")
	}
}

func (a *App) get(w http.ResponseWriter, r *http.Request, p string) {
	if f, ok := staticFiles[p]; ok {
		b, _ := static.ReadFile(f[0])
		a.send(w, 200, b, f[1], "")
		return
	}
	switch p {
	case "api/me":
		a.send(w, 200, map[string]bool{"auth": a.validSession(sessionCookie(r))}, "", "")
	case "api/state":
		if !a.validSession(sessionCookie(r)) {
			a.jsonErr(w, 401, "Нужно войти")
			return
		}
		s, err := a.apiState()
		if err != nil {
			a.jsonErr(w, 502, "Панель управления не ответила: "+err.Error())
			return
		}
		a.send(w, 200, s, "", "")
	default:
		a.jsonErr(w, 404, "not found")
	}
}

func (a *App) post(w http.ResponseWriter, r *http.Request, p string) {
	// CSRF: own header + same origin (the cookie is SameSite=Strict too)
	origin, hasOrigin := r.Header["Origin"]
	if r.Header.Get("X-GK") != "1" || (a.Set.Origin != "" && hasOrigin && (len(origin) != 1 || origin[0] != a.Set.Origin)) {
		a.jsonErr(w, 403, "forbidden")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 65536))
	if err != nil {
		a.jsonErr(w, 400, "bad json")
		return
	}
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	var b map[string]any
	if json.Unmarshal(raw, &b) != nil || b == nil {
		a.jsonErr(w, 400, "bad json")
		return
	}
	switch p {
	case "api/login":
		ip := clientIP(r)
		if a.lockedOut(ip) {
			a.jsonErr(w, 429, "Слишком много попыток, подождите 15 минут")
			return
		}
		if !a.checkPw(str(b["password"])) {
			a.loginFailed(ip, false)
			a.event("login-fail", "", ip, "страница")
			time.Sleep(a.failDelay)
			a.jsonErr(w, 401, "Неверный пароль")
			return
		}
		a.loginFailed(ip, true)
		a.event("login", "", ip, "страница")
		tok, err := a.newSession()
		if err != nil {
			a.jsonErr(w, 502, "Ошибка: "+err.Error())
			return
		}
		a.send(w, 200, map[string]bool{"ok": true}, "", a.cookieFor(tok, sessionTTL))
		return
	case "api/logout":
		a.dropSession(sessionCookie(r))
		a.send(w, 200, map[string]bool{"ok": true}, "", a.cookieFor("", 0))
		return
	}
	routes := map[string]func(map[string]any) error{
		"api/settings": a.apiSettings, "api/schedule": a.apiSchedule,
		"api/schedule/delete": a.apiScheduleDelete, "api/override": a.apiOverride,
	}
	route, ok := routes[p]
	if !ok {
		a.jsonErr(w, 404, "not found")
		return
	}
	if !a.validSession(sessionCookie(r)) {
		a.jsonErr(w, 401, "Нужно войти")
		return
	}
	if err := route(b); err != nil {
		var bad Bad
		if errors.As(err, &bad) {
			a.jsonErr(w, 400, string(bad))
			return
		}
		log.Printf("%s: %v", p, err)
		a.jsonErr(w, 502, "Ошибка: "+err.Error())
		return
	}
	a.send(w, 200, map[string]bool{"ok": true}, "", "")
}
