package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePanel is a management API with a list of accounts and their enable flags.
type fakePanel struct {
	mu      sync.Mutex
	enabled map[string]bool
	groups  map[string]string
	calls   []string
	fail    bool
}

func (f *fakePanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer T" {
		w.WriteHeader(401)
		return
	}
	reply := func(obj any) { json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj}) }
	switch r.URL.Path {
	case "/x/panel/api/clients/list":
		list := []map[string]any{}
		for e, en := range f.enabled {
			list = append(list, map[string]any{"email": e, "enable": en, "group": f.groups[e], "comment": "",
				"traffic": map[string]any{"lastOnline": 1700000000123}})
		}
		reply(list)
	case "/x/panel/api/clients/bulkEnable", "/x/panel/api/clients/bulkDisable":
		var b struct{ Emails []string }
		json.NewDecoder(r.Body).Decode(&b)
		on := strings.HasSuffix(r.URL.Path, "Enable")
		f.calls = append(f.calls, filepath.Base(r.URL.Path)+":"+strings.Join(b.Emails, ","))
		if f.fail {
			json.NewEncoder(w).Encode(map[string]any{"success": false, "msg": "boom"})
			return
		}
		for _, e := range b.Emails {
			if _, ok := f.enabled[e]; ok {
				f.enabled[e] = on
			}
		}
		reply(nil)
	default:
		w.WriteHeader(404)
	}
}

func (f *fakePanel) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestApp(t *testing.T) (*App, *fakePanel, *clock) {
	t.Helper()
	fp := &fakePanel{enabled: map[string]bool{"alice": true, "bob": true, "service-1": true, "sys": true},
		groups: map[string]string{"sys": "System"}}
	srv := httptest.NewTLSServer(fp)
	t.Cleanup(srv.Close)
	etc, vr := t.TempDir(), t.TempDir()
	settings := map[string]any{"base_path": "/gk", "origin": "https://example.com",
		"api":       map[string]any{"base": srv.URL + "/x", "token": "T", "verify_tls": false},
		"protected": map[string]any{"prefixes": []string{"service-"}, "groups": []string{"System"}}}
	if err := jsave(filepath.Join(etc, "settings.json"), settings); err != nil {
		t.Fatal(err)
	}
	a, err := NewApp(etc, vr)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Europe/Moscow")
	c := &clock{time.Date(2026, 12, 14, 12, 0, 0, 0, loc)} // Monday
	a.now, a.failDelay = c.now, 0
	return a, fp, c
}

func msk(t *testing.T, s string) time.Time {
	loc, _ := time.LoadLocation("Europe/Moscow")
	d, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestInWindow(t *testing.T) {
	night := &Schedule{From: "23:30", To: "07:30", Days: []string{"mon"}}
	day := &Schedule{From: "09:00", To: "18:00", Days: []string{"mon", "tue"}}
	all := &Schedule{From: "10:00", To: "11:00"}
	cases := []struct {
		s    *Schedule
		at   string
		want bool
	}{
		{night, "2026-12-14 23:29", false}, // Monday
		{night, "2026-12-14 23:30", true},
		{night, "2026-12-15 07:29", true}, // Tuesday morning belongs to Monday's window
		{night, "2026-12-15 07:30", false},
		{night, "2026-12-15 23:45", false}, // Tuesday is not in days
		{night, "2026-12-14 03:00", false}, // Monday morning belongs to Sunday
		{day, "2026-12-15 09:00", true},
		{day, "2026-12-15 18:00", false},
		{day, "2026-12-16 10:00", false},
		{all, "2026-12-20 10:30", true}, // no days = every day
		{&Schedule{From: "10:00", To: "10:00"}, "2026-12-14 10:00", false},
	}
	for _, c := range cases {
		if got := inWindow(c.s, msk(t, c.at)); got != c.want {
			t.Errorf("%s–%s at %s: got %v", c.s.From, c.s.To, c.at, got)
		}
	}
}

func TestFmtUntil(t *testing.T) {
	a, _, _ := newTestApp(t)
	now := msk(t, "2026-12-14 22:00")
	for ts, want := range map[string]string{
		"2026-12-14 23:00": "23:00", "2026-12-15 07:00": "завтра 07:00", "2026-12-17 07:00": "17.12 07:00"} {
		if got := a.fmtUntil(msk(t, ts).Unix(), now); got != want {
			t.Errorf("%s: got %q want %q", ts, got, want)
		}
	}
}

func TestScheduleSwitchesAndRestores(t *testing.T) {
	a, fp, c := newTestApp(t)
	cfg := &Config{Enabled: true, Overrides: map[string]*Override{}, Schedules: []*Schedule{
		{ID: "n1", Name: "Ночь", Days: Days, From: "23:30", To: "07:30", Enabled: true, Clients: []string{"alice"}}}}
	a.saveConfig(cfg)

	c.t = msk(t, "2026-12-14 23:31")
	if err := a.Tick("расписание"); err != nil {
		t.Fatal(err)
	}
	if got := fp.takeCalls(); len(got) != 1 || got[0] != "bulkDisable:alice" {
		t.Fatalf("calls %v", got)
	}
	st, _ := a.loadState()
	if st["alice"].Applied == nil || *st["alice"].Applied || st["alice"].Why != "«Ночь» до 07:30" {
		t.Fatalf("state %+v", st["alice"])
	}
	// nothing to do on the next pass
	c.t = msk(t, "2026-12-15 03:00")
	a.Tick("расписание")
	if got := fp.takeCalls(); len(got) != 0 {
		t.Fatalf("unexpected calls %v", got)
	}
	// the window ends: opened again and forgotten on the next pass
	c.t = msk(t, "2026-12-15 07:30")
	a.Tick("расписание")
	if got := fp.takeCalls(); len(got) != 1 || got[0] != "bulkEnable:alice" {
		t.Fatalf("calls %v", got)
	}
	st, _ = a.loadState()
	if st["alice"].Why != "вне расписания" {
		t.Fatalf("state %+v", st["alice"])
	}
	a.Tick("расписание")
	st, _ = a.loadState()
	if _, ok := st["alice"]; ok {
		t.Fatalf("alice still in state: %+v", st["alice"])
	}
	ev := a.events(10)
	if len(ev) != 2 || ev[0].Kind != "on" || ev[1].Kind != "off" || ev[1].By != "расписание" {
		t.Fatalf("events %+v", ev)
	}
}

func TestGlobalSwitchOffAndDisabledSchedule(t *testing.T) {
	a, fp, c := newTestApp(t)
	c.t = msk(t, "2026-12-14 23:31")
	a.saveConfig(&Config{Enabled: false, Overrides: map[string]*Override{}, Schedules: []*Schedule{
		{ID: "n1", Name: "Ночь", From: "23:30", To: "07:30", Enabled: true, Clients: []string{"alice"}},
		{ID: "n2", Name: "Off", From: "23:30", To: "07:30", Enabled: false, Clients: []string{"bob"}}}})
	a.Tick("расписание")
	cfg, _ := a.loadConfig()
	cfg.Enabled = true
	a.saveConfig(cfg)
	if got := fp.takeCalls(); len(got) != 0 {
		t.Fatalf("switched with schedules off: %v", got)
	}
	a.Tick("расписание")
	if got := fp.takeCalls(); len(got) != 1 || got[0] != "bulkDisable:alice" {
		t.Fatalf("calls %v", got)
	}
}

func TestOverrideAndExpiry(t *testing.T) {
	a, fp, c := newTestApp(t)
	c.t = msk(t, "2026-12-14 12:00")
	until := msk(t, "2026-12-14 13:00").Unix()
	a.saveConfig(&Config{Overrides: map[string]*Override{"bob": {Want: false, Until: &until, At: c.t.Unix()}}})
	a.Tick("расписание")
	if got := fp.takeCalls(); len(got) != 1 || got[0] != "bulkDisable:bob" {
		t.Fatalf("calls %v", got)
	}
	st, _ := a.loadState()
	if st["bob"].Why != "закрыт вручную до 13:00" {
		t.Fatalf("why %q", st["bob"].Why)
	}
	c.t = msk(t, "2026-12-14 13:00")
	a.Tick("расписание")
	if got := fp.takeCalls(); len(got) != 1 || got[0] != "bulkEnable:bob" {
		t.Fatalf("calls %v", got)
	}
	cfg, _ := a.loadConfig()
	if len(cfg.Overrides) != 0 {
		t.Fatalf("override not dropped: %v", cfg.Overrides)
	}
	if ev := a.events(5); ev[1].Kind != "expired" {
		t.Fatalf("events %+v", ev)
	}
}

func TestFailuresAreCountedAndReported(t *testing.T) {
	a, fp, c := newTestApp(t)
	c.t = msk(t, "2026-12-14 23:31")
	a.saveConfig(&Config{Enabled: true, Schedules: []*Schedule{
		{ID: "n1", Name: "Ночь", From: "23:30", To: "07:30", Enabled: true, Clients: []string{"alice"}}}})
	fp.fail = true
	for i := 0; i < 10; i++ {
		a.Tick("расписание")
	}
	st, _ := a.loadState()
	if st["alice"].Fail != 10 || st["alice"].Applied != nil {
		t.Fatalf("state %+v", st["alice"])
	}
	ev := a.events(20)
	if len(ev) != 3 || !strings.Contains(ev[0].Why, "попытка 10") || !strings.Contains(ev[2].Why, "не удалось закрыть доступ: clients/bulkDisable: boom (попытка 1)") {
		t.Fatalf("events %+v", ev)
	}
	h := a.heartbeat(HealthRecord{})
	if len(h.Failing) != 1 || h.Failing[0] != "alice" {
		t.Fatalf("health %+v", h)
	}
	fp.fail = false
	a.Tick("расписание")
	st, _ = a.loadState()
	if st["alice"].Fail != 0 || *st["alice"].Applied {
		t.Fatalf("state %+v", st["alice"])
	}
}

func TestHealth(t *testing.T) {
	a, fp, c := newTestApp(t)
	if h := a.Health(c.t.Unix()); h["ok"] != false || !strings.Contains(strings.Join(h["problems"].([]string), ";"), "not run yet") {
		t.Fatalf("%v", h)
	}
	a.saveConfig(&Config{Overrides: map[string]*Override{"ghost": {Want: false}}})
	a.heartbeat(HealthRecord{})
	h := a.Health(c.t.Unix() + 10)
	if h["ok"] != false || h["age"] != int64(10) || h["accounts"] != float64(4) {
		t.Fatalf("%v", h)
	}
	p := strings.Join(h["problems"].([]string), ";")
	if !strings.Contains(p, "scheduled but unknown to the API: ghost") || !strings.Contains(p, "cannot switch: ghost") {
		t.Fatalf("%s", p)
	}
	a.saveConfig(&Config{})
	os.Remove(a.path("state.json"))
	a.heartbeat(HealthRecord{})
	if h := a.Health(c.t.Unix()); h["ok"] != true {
		t.Fatalf("%v", h)
	}
	if h := a.Health(c.t.Unix() + 200); h["ok"] != false {
		t.Fatalf("stall not reported: %v", h)
	}
	_ = fp
}

func TestPythonCompatiblePasswordHash(t *testing.T) {
	a, _, _ := newTestApp(t)
	jsave(filepath.Join(a.Etc, "auth.json"), authFile{Salt: "00112233445566778899aabbccddeeff",
		Hash: "e01e47deb659caa83525be9c657db93a7b87098b897d4d2382598f96ea0ba4fda3dba52fcf394dfed0ca8a4d72b0e4a51513b19fec690e5361d0d30c77845595"})
	if !a.checkPw("correct horse battery") || a.checkPw("wrong") || a.checkPw("") {
		t.Fatal("hash made by the Python version is not accepted")
	}
}

func TestReadsPythonFiles(t *testing.T) {
	a, fp, c := newTestApp(t)
	os.WriteFile(a.path("config.json"), []byte(`{
 "enabled": true,
 "schedules": [
  {"id": "8a1b2c3d", "name": "Ночь", "days": ["mon","tue","wed","thu","fri","sat","sun"], "from": "23:30", "to": "07:30", "enabled": true, "clients": ["alice", "bob"]},
  {"id": "old", "name": "Без флага", "days": [], "from": "10:00", "to": "11:00", "clients": []}
 ],
 "overrides": {"bob": {"want": true, "until": null, "at": 1797539402}}
}`), 0o600)
	os.WriteFile(a.path("state.json"), []byte(`{"alice": {"applied": false, "at": 1797539402, "why": "«Ночь» до 07:30"}, "bob": {"applied": true, "at": 1797539402, "why": "открыт вручную"}}`), 0o600)
	os.WriteFile(a.path("sessions.json"), []byte(`{"`+tokenHash("tok")+`": 1999999999.5}`), 0o600)
	fp.enabled["alice"] = false
	c.t = msk(t, "2026-12-14 23:56")
	if err := a.Tick("расписание"); err != nil {
		t.Fatal(err)
	}
	if got := fp.takeCalls(); len(got) != 0 {
		t.Fatalf("a running night must not be switched again: %v", got)
	}
	cfg, _ := a.loadConfig()
	if !cfg.Schedules[1].Enabled {
		t.Fatal("a schedule without the enabled key must be enabled")
	}
	if !a.validSession("tok") {
		t.Fatal("session from the Python version is not valid")
	}
}

func TestVersionMatchesReleases(t *testing.T) {
	top, err := releasesTop()
	if err != nil || top != Version {
		t.Fatalf("releases.json top %q, Version %q, %v", top, Version, err)
	}
}

// ---------- HTTP ----------

func do(t *testing.T, a *App, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "10.0.0.1:1234"
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func login(t *testing.T, a *App) string {
	t.Helper()
	if err := a.SetPassword("very-long-password"); err != nil {
		t.Fatal(err)
	}
	w := do(t, a, "POST", "/api/login", `{"password":"very-long-password"}`, map[string]string{"X-GK": "1"})
	if w.Code != 200 {
		t.Fatalf("login %d %s", w.Code, w.Body)
	}
	ck := w.Header().Get("Set-Cookie")
	for _, want := range []string{"Path=/gk/", "HttpOnly", "Secure", "SameSite=Strict", "Max-Age=2592000"} {
		if !strings.Contains(ck, want) {
			t.Fatalf("cookie %q lacks %s", ck, want)
		}
	}
	return strings.SplitN(ck, ";", 2)[0]
}

func TestHTTPAuthAndCSRF(t *testing.T) {
	a, _, _ := newTestApp(t)
	if w := do(t, a, "GET", "/", "", nil); w.Code != 200 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("index %d", w.Code)
	}
	if w := do(t, a, "GET", "/api/state", "", nil); w.Code != 401 {
		t.Fatalf("state without session: %d", w.Code)
	}
	if w := do(t, a, "POST", "/api/settings", `{}`, nil); w.Code != 403 {
		t.Fatalf("no X-GK: %d", w.Code)
	}
	if w := do(t, a, "POST", "/api/settings", `{}`, map[string]string{"X-GK": "1", "Origin": "https://evil.example"}); w.Code != 403 {
		t.Fatalf("foreign origin: %d", w.Code)
	}
	if w := do(t, a, "POST", "/api/settings", `[1]`, map[string]string{"X-GK": "1"}); w.Code != 400 {
		t.Fatalf("not an object: %d", w.Code)
	}
	if w := do(t, a, "POST", "/api/settings", `{}`, map[string]string{"X-GK": "1"}); w.Code != 401 {
		t.Fatalf("no session: %d", w.Code)
	}
	if w := do(t, a, "PUT", "/api/settings", `{}`, nil); w.Code != 501 {
		t.Fatalf("PUT: %d", w.Code)
	}
	ck := login(t, a)
	if w := do(t, a, "GET", "/api/me", "", map[string]string{"Cookie": ck}); !strings.Contains(w.Body.String(), `"auth":true`) {
		t.Fatalf("me %s", w.Body)
	}
	do(t, a, "POST", "/api/logout", `{}`, map[string]string{"X-GK": "1", "Cookie": ck})
	if w := do(t, a, "GET", "/api/state", "", map[string]string{"Cookie": ck}); w.Code != 401 {
		t.Fatalf("session survived logout: %d", w.Code)
	}
}

func TestHTTPLockout(t *testing.T) {
	a, _, _ := newTestApp(t)
	a.SetPassword("very-long-password")
	for i := 0; i < 5; i++ {
		if w := do(t, a, "POST", "/api/login", `{"password":"nope"}`, map[string]string{"X-GK": "1", "X-Real-IP": "1.2.3.4"}); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	if w := do(t, a, "POST", "/api/login", `{"password":"very-long-password"}`, map[string]string{"X-GK": "1", "X-Real-IP": "1.2.3.4"}); w.Code != 429 {
		t.Fatalf("not locked out: %d", w.Code)
	}
	if w := do(t, a, "POST", "/api/login", `{"password":"very-long-password"}`, map[string]string{"X-GK": "1", "X-Real-IP": "5.6.7.8"}); w.Code != 200 {
		t.Fatalf("other address locked out: %d", w.Code)
	}
}

func TestHTTPScheduleOverrideState(t *testing.T) {
	a, fp, c := newTestApp(t)
	ck := login(t, a)
	h := map[string]string{"X-GK": "1", "Cookie": ck, "Origin": "https://example.com"}
	post := func(path, body string) *httptest.ResponseRecorder { return do(t, a, "POST", path, body, h) }

	for body, want := range map[string]string{
		`{"name":" ","from":"23:30","to":"07:30","days":["mon"]}`:                   "Нужно название",
		`{"name":"N","from":"24:00","to":"07:30","days":["mon"]}`:                   "Время в формате",
		`{"name":"N","from":"23:30","to":"23:30","days":["mon"]}`:                   "Время в формате",
		`{"name":"N","from":"23:30","to":"07:30","days":["xx"]}`:                    "хотя бы один день",
		`{"name":"N","from":"23:30","to":"07:30","days":["mon"],"clients":["zed"]}`: "Нет такого клиента: zed",
		`{"name":"N","from":"23:30","to":"07:30","days":["mon"],"clients":["sys"]}`: "служебный",
		`{"id":"nope","name":"N","from":"23:30","to":"07:30","days":["mon"]}`:       "Расписание не найдено",
	} {
		if w := post("/api/schedule", body); w.Code != 400 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	c.t = msk(t, "2026-12-14 23:40")
	if w := post("/api/settings", `{"enabled":true}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	w := post("/api/schedule", `{"name":"  Ночь  ","from":"23:30","to":"07:30","days":["sun","mon"],"clients":["alice","alice"]}`)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	if got := fp.takeCalls(); len(got) != 1 || got[0] != "bulkDisable:alice" {
		t.Fatalf("the change must be applied at once: %v", got)
	}
	cfg, _ := a.loadConfig()
	s := cfg.Schedules[0]
	if s.Name != "Ночь" || strings.Join(s.Days, ",") != "mon,sun" || len(s.Clients) != 1 || !s.Enabled || len(s.ID) != 8 {
		t.Fatalf("%+v", s)
	}
	// open alice by hand for 60 minutes, then until 07:00, then back to the schedule
	if w := post("/api/override", `{"email":"alice","want":true,"minutes":"60"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	cfg, _ = a.loadConfig()
	if o := cfg.Overrides["alice"]; !o.Want || *o.Until != c.t.Unix()+3600 {
		t.Fatalf("%+v", o)
	}
	if w := post("/api/override", `{"email":"alice","want":false,"until":"07:00"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	cfg, _ = a.loadConfig()
	if o := cfg.Overrides["alice"]; o.Want || *o.Until != msk(t, "2026-12-15 07:00").Unix() {
		t.Fatalf("%+v", o)
	}
	if w := post("/api/override", `{"email":"sys","want":false}`); w.Code != 400 {
		t.Fatalf("service account switched: %s", w.Body)
	}

	w = do(t, a, "GET", "/api/state", "", h)
	var st map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if st["version"] != Version || st["enabled"] != true {
		t.Fatalf("%v", st)
	}
	sch := st["schedules"].([]any)[0].(map[string]any)
	if sch["active"] != true {
		t.Fatalf("schedule %v", sch)
	}
	var alice, sys map[string]any
	for _, x := range st["clients"].([]any) {
		m := x.(map[string]any)
		switch m["email"] {
		case "alice":
			alice = m
		case "sys":
			sys = m
		}
	}
	if alice["why"] != "закрыт вручную до завтра 07:00" || alice["want"] != false || alice["lastOnline"] != float64(1700000000) ||
		alice["override"] == nil || len(alice["schedules"].([]any)) != 1 {
		t.Fatalf("alice %v", alice)
	}
	if sys["service"] != true || sys["want"] != nil || sys["applied"] != nil {
		t.Fatalf("sys %v", sys)
	}
	if len(st["events"].([]any)) == 0 {
		t.Fatal("no events")
	}
	if w := post("/api/override", `{"email":"alice","want":null}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	id := s.ID
	if w := post("/api/schedule/delete", `{"id":"`+id+`"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if got := fp.takeCalls(); len(got) == 0 || got[len(got)-1] != "bulkEnable:alice" {
		t.Fatalf("alice must be opened when the schedule is gone: %v", got)
	}
}
