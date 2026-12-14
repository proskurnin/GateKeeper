#!/usr/bin/env python3
"""GateKeeper: access schedules for accounts of a service with a management API.

One process serves the web page and runs the scheduler (every minute and right
after every change). An account is switched by its "enable" flag through the
panel API:  GET clients/list,  POST clients/bulkEnable | clients/bulkDisable
with {"emails": [...]}, Bearer token.

Files (paths can be moved with GK_ETC / GK_VAR):
  /etc/gatekeeper/settings.json   site settings and API access, see settings.example.json
  /etc/gatekeeper/auth.json       scrypt hash of the page password (set-password)
  /var/lib/gatekeeper/config.json schedules, manual overrides, global switch
  /var/lib/gatekeeper/state.json  what the scheduler applied last
  /var/lib/gatekeeper/health.json  written by the scheduler every minute (see health)
  /var/lib/gatekeeper/sessions.json, events.jsonl

  app.py                serve (default)
  app.py set-password   read a new password from stdin
  app.py tick           one scheduler pass and exit
  app.py health         print the scheduler's health as JSON; exit code 1 on a problem
"""
import datetime, hashlib, hmac, json, os, re, secrets, ssl, sys, threading, time, traceback, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from zoneinfo import ZoneInfo

VERSION = '1.3.0'  # = top entry of releases.json
ETC = Path(os.environ.get('GK_ETC', '/etc/gatekeeper'))
VAR = Path(os.environ.get('GK_VAR', '/var/lib/gatekeeper'))
APP = Path(__file__).resolve().parent
DAYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun']
SESSION_TTL = 30 * 86400
API_CHECK_EVERY = 600  # read the account list this often even when nothing has to be switched
STALL_AFTER = 180      # health: the scheduler must have finished a pass within this many seconds
LOCK = threading.RLock()


def load_settings():
    try:
        s = json.loads((ETC / 'settings.json').read_text())
    except FileNotFoundError:
        s = {}
    s.setdefault('listen', '127.0.0.1')
    s.setdefault('port', 18790)
    s.setdefault('base_path', '/')
    s.setdefault('origin', '')
    s.setdefault('timezone', 'Europe/Moscow')
    s.setdefault('protected', {})
    s.setdefault('notice', '')
    s.setdefault('api', {})
    return s


SET = load_settings()
TZ = ZoneInfo(SET['timezone'])
BASE = SET['base_path'] if SET['base_path'].endswith('/') else SET['base_path'] + '/'


def is_service(c):
    """Accounts that are shown but never switched (configured in settings.protected)."""
    e, g = c.get('email', ''), c.get('group') or ''
    p = SET['protected']
    return any(e.startswith(x) for x in p.get('prefixes', [])) or e in p.get('emails', []) or g in p.get('groups', [])


# ---------- files ----------
def jload(p, default):
    try:
        return json.loads(p.read_text())
    except FileNotFoundError:
        return default


def jsave(p, data):
    p.parent.mkdir(parents=True, exist_ok=True)
    tmp = p.with_name(p.name + '.tmp')
    tmp.write_text(json.dumps(data, ensure_ascii=False, indent=1))
    os.chmod(tmp, 0o600)
    os.replace(tmp, p)


def load_cfg():
    c = jload(VAR / 'config.json', {})
    c.setdefault('enabled', False)
    c.setdefault('schedules', [])
    c.setdefault('overrides', {})
    return c


def event(kind, email='', why='', by=''):
    e = {'t': int(time.time()), 'kind': kind, 'email': email, 'why': why, 'by': by}
    VAR.mkdir(parents=True, exist_ok=True)
    with open(VAR / 'events.jsonl', 'a') as f:
        f.write(json.dumps(e, ensure_ascii=False) + '\n')
    print(f'{kind} {email} {why} {by}'.strip(), flush=True)


def events(n=100):
    try:
        lines = (VAR / 'events.jsonl').read_text().splitlines()
    except FileNotFoundError:
        return []
    if len(lines) > 5000:  # keep the file small
        (VAR / 'events.jsonl').write_text('\n'.join(lines[-2000:]) + '\n')
    return [json.loads(x) for x in lines[-n:]][::-1]


# ---------- panel ----------
_CTX = ssl.create_default_context()
_CTX.check_hostname = False
_CTX.verify_mode = ssl.CERT_NONE  # local panel with its own certificate
if SET['api'].get('verify_tls'):
    _CTX = ssl.create_default_context()


def panel(method, path, body=None):
    p = SET['api']
    h = {'Authorization': 'Bearer ' + p['token']}
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        h['Content-Type'] = 'application/json'
    r = urllib.request.Request(p['base'].rstrip('/') + '/panel/api/' + path, data=data, headers=h, method=method)
    d = json.load(urllib.request.urlopen(r, timeout=60, context=_CTX))
    if not d.get('success'):
        raise RuntimeError(f'{path}: {d.get("msg")}')
    return d.get('obj')


def panel_clients():
    return panel('GET', 'clients/list')


def set_enabled(email, enable):
    panel('POST', 'clients/bulkEnable' if enable else 'clients/bulkDisable', {'emails': [email]})
    now = {c['email']: bool(c.get('enable')) for c in panel_clients()}
    if now.get(email) != enable:
        raise RuntimeError('панель не переключила клиента')


# ---------- schedule logic ----------
def hm(s):
    h, m = s.split(':')
    return int(h) * 60 + int(m)


def in_window(s, now):
    mins = now.hour * 60 + now.minute
    today, yday = DAYS[now.weekday()], DAYS[(now.weekday() - 1) % 7]
    days = s.get('days') or DAYS
    a, b = hm(s['from']), hm(s['to'])
    if a < b:
        return today in days and a <= mins < b
    if a > b:
        return (today in days and mins >= a) or (yday in days and mins < b)
    return False


def fmt_until(ts, now):
    d = datetime.datetime.fromtimestamp(ts, TZ)
    if d.date() == now.date():
        return d.strftime('%H:%M')
    if d.date() == (now + datetime.timedelta(days=1)).date():
        return 'завтра ' + d.strftime('%H:%M')
    return d.strftime('%d.%m %H:%M')


def wanted(cfg, email, now):
    """(True|False|None, why). None = not managed right now."""
    ov = cfg['overrides'].get(email)
    if ov and (not ov.get('until') or ov['until'] > now.timestamp()):
        until = f' до {fmt_until(ov["until"], now)}' if ov.get('until') else ''
        return ov['want'], ('открыт вручную' if ov['want'] else 'закрыт вручную') + until
    if cfg['enabled']:
        for s in cfg['schedules']:
            if s.get('enabled', True) and email in s.get('clients', []) and in_window(s, now):
                return False, f'«{s["name"]}» до {s["to"]}'
    return None, ''


def tick(by='расписание'):
    with LOCK:
        cfg, st = load_cfg(), jload(VAR / 'state.json', {})
        now = datetime.datetime.now(TZ)
        # drop expired overrides
        gone = [e for e, o in cfg['overrides'].items() if o.get('until') and o['until'] <= now.timestamp()]
        for e in gone:
            del cfg['overrides'][e]
            event('expired', e, 'ручной режим закончился', by)
        if gone:
            jsave(VAR / 'config.json', cfg)
        emails = set(st) | set(cfg['overrides']) | {e for s in cfg['schedules'] for e in s.get('clients', [])}
        changed = False
        for e in sorted(emails):
            want, why = wanted(cfg, e, now)
            applied = st.get(e, {}).get('applied')
            if want is None:
                if applied is False:
                    want, why = True, 'вне расписания'
                else:
                    if e in st:
                        del st[e]
                        changed = True
                    continue
            if applied == want:
                continue
            try:
                set_enabled(e, want)
            except Exception as ex:
                n = st.setdefault(e, {}).get('fail', 0) + 1
                st[e]['fail'] = n
                changed = True
                if n in (1, 3, 10) or n % 60 == 0:
                    event('error', e, f'не удалось {"открыть" if want else "закрыть"} доступ: {ex} (попытка {n})', by)
                continue
            st[e] = {'applied': want, 'at': int(now.timestamp()), 'why': why}
            changed = True
            event('on' if want else 'off', e, why, by)
        if changed:
            jsave(VAR / 'state.json', st)


def check_api(cfg):
    """Read the account list: proves the API answers and finds scheduled accounts it no longer has."""
    known = {c.get('email') for c in panel_clients()}
    names = set(cfg['overrides']) | {e for s in cfg['schedules'] for e in s.get('clients', [])}
    return len(known), sorted(names - known)


def heartbeat(h):
    """One scheduler pass plus the health record. Returns the updated record."""
    h = dict(h, version=VERSION)
    try:
        tick()
        h['tick_error'] = ''
    except Exception as ex:
        traceback.print_exc()
        h['tick_error'] = str(ex)[:300]
    now = int(time.time())
    if h.get('api_error') or now - h.get('api_t', 0) >= API_CHECK_EVERY - 5:
        try:
            h['accounts'], h['missing'] = check_api(load_cfg())
            h.update(api_t=now, api_error='')
        except Exception as ex:
            h['api_error'] = str(ex)[:300]
    h['failing'] = sorted(e for e, v in jload(VAR / 'state.json', {}).items() if v.get('fail'))
    h['t'] = now
    try:
        jsave(VAR / 'health.json', h)
    except Exception:
        traceback.print_exc()
    return h


def scheduler():
    h = {k: v for k, v in jload(VAR / 'health.json', {}).items() if k in ('api_t', 'accounts', 'missing')}
    while True:
        h = heartbeat(h)
        time.sleep(60 - time.time() % 60 + 2)


def health(now=None):
    """Read-only summary of health.json for monitoring."""
    now = int(now or time.time())
    h = jload(VAR / 'health.json', {})
    problems = []
    if not h:
        problems.append('scheduler has not run yet')
    else:
        age = now - h.get('t', 0)
        if age > STALL_AFTER:
            problems.append(f'scheduler stalled: last pass {age} s ago')
        if h.get('tick_error'):
            problems.append('scheduler error: ' + h['tick_error'])
        if h.get('api_error'):
            problems.append('API error: ' + h['api_error'])
        elif now - h.get('api_t', 0) > 3 * API_CHECK_EVERY:
            problems.append(f'API not checked for {now - h.get("api_t", 0)} s')
        if h.get('failing'):
            problems.append('cannot switch: ' + ', '.join(h['failing']))
        if h.get('missing'):
            problems.append('scheduled but unknown to the API: ' + ', '.join(h['missing']))
        if h.get('version') != VERSION:
            problems.append(f'running {h.get("version")}, installed {VERSION}: restart the service')
    return dict(h, ok=not problems, problems=problems, age=now - h.get('t', now))


# ---------- auth ----------
def hash_pw(pw, salt):
    return hashlib.scrypt(pw.encode(), salt=salt, n=2 ** 15, r=8, p=1, maxmem=64 * 1024 * 1024).hex()


def check_pw(pw):
    a = jload(ETC / 'auth.json', None)
    if not a or not pw:
        return False
    return hmac.compare_digest(hash_pw(pw, bytes.fromhex(a['salt'])), a['hash'])


FAILS = {}  # ip -> [ts]


def locked_out(ip):
    now = time.time()
    for k in list(FAILS):
        FAILS[k] = [t for t in FAILS[k] if now - t < 900]
        if not FAILS[k]:
            del FAILS[k]
    return len(FAILS.get(ip, [])) >= 5 or sum(len(v) for v in FAILS.values()) >= 30


def sessions():
    s = jload(VAR / 'sessions.json', {})
    now = time.time()
    return {k: v for k, v in s.items() if v > now}


def new_session():
    tok = secrets.token_urlsafe(32)
    with LOCK:
        s = sessions()
        s[hashlib.sha256(tok.encode()).hexdigest()] = time.time() + SESSION_TTL
        jsave(VAR / 'sessions.json', s)
    return tok


def valid_session(tok):
    return bool(tok) and hashlib.sha256(tok.encode()).hexdigest() in sessions()


def drop_session(tok):
    with LOCK:
        s = sessions()
        s.pop(hashlib.sha256((tok or '').encode()).hexdigest(), None)
        jsave(VAR / 'sessions.json', s)


# ---------- API ----------
TIME_RE = re.compile(r'^([01]\d|2[0-3]):[0-5]\d$')


class Bad(Exception):
    pass


def api_state():
    cfg, st = load_cfg(), jload(VAR / 'state.json', {})
    now = datetime.datetime.now(TZ)
    out = []
    for c in panel_clients():
        e = c['email']
        want, why = wanted(cfg, e, now)
        tr = c.get('traffic') or {}
        out.append({
            'email': e, 'group': c.get('group') or '', 'comment': c.get('comment') or '',
            'enable': bool(c.get('enable')), 'service': is_service(c),
            'lastOnline': int((tr.get('lastOnline') or 0) / 1000),
            'want': want, 'why': why, 'override': cfg['overrides'].get(e),
            'applied': st.get(e, {}).get('applied'), 'fail': st.get(e, {}).get('fail', 0),
            'schedules': [s['id'] for s in cfg['schedules'] if e in s.get('clients', [])],
        })
    for s in cfg['schedules']:
        s['active'] = bool(cfg['enabled'] and s.get('enabled', True) and in_window(s, now))
    return {'version': VERSION, 'notice': SET['notice'], 'now': int(now.timestamp()), 'enabled': cfg['enabled'], 'schedules': cfg['schedules'],
            'clients': out, 'events': events(80)}


def known_clients():
    return {c['email']: c for c in panel_clients()}


def api_settings(b):
    with LOCK:
        cfg = load_cfg()
        cfg['enabled'] = bool(b.get('enabled'))
        jsave(VAR / 'config.json', cfg)
        event('settings', '', 'расписания включены' if cfg['enabled'] else 'расписания выключены', 'страница')
    tick('страница')


def api_schedule(b):
    name = str(b.get('name', '')).strip()[:40]
    if not name:
        raise Bad('Нужно название')
    f, t = str(b.get('from', '')), str(b.get('to', ''))
    if not TIME_RE.match(f) or not TIME_RE.match(t) or f == t:
        raise Bad('Время в формате ЧЧ:ММ, начало и конец разные')
    days = [d for d in DAYS if d in (b.get('days') or [])]
    if not days:
        raise Bad('Выберите хотя бы один день')
    kc = known_clients()
    clients = []
    for e in b.get('clients') or []:
        if e not in kc:
            raise Bad(f'Нет такого клиента: {e}')
        if is_service(kc[e]):
            raise Bad(f'{e} — служебный клиент, его не трогаем')
        if e not in clients:
            clients.append(e)
    with LOCK:
        cfg = load_cfg()
        sid = b.get('id')
        s = next((x for x in cfg['schedules'] if x['id'] == sid), None) if sid else None
        if sid and not s:
            raise Bad('Расписание не найдено')
        if not s:
            s = {'id': secrets.token_hex(4)}
            cfg['schedules'].append(s)
        s.update(name=name, days=days, **{'from': f, 'to': t}, enabled=bool(b.get('enabled', True)), clients=clients)
        jsave(VAR / 'config.json', cfg)
        event('edit', '', f'расписание «{name}» сохранено', 'страница')
    tick('страница')


def api_schedule_delete(b):
    with LOCK:
        cfg = load_cfg()
        s = next((x for x in cfg['schedules'] if x['id'] == b.get('id')), None)
        if not s:
            raise Bad('Расписание не найдено')
        cfg['schedules'].remove(s)
        jsave(VAR / 'config.json', cfg)
        event('edit', '', f'расписание «{s["name"]}» удалено', 'страница')
    tick('страница')


def api_override(b):
    e = b.get('email')
    kc = known_clients()
    if e not in kc:
        raise Bad('Нет такого клиента')
    if is_service(kc[e]):
        raise Bad('Служебный клиент, его не трогаем')
    with LOCK:
        cfg = load_cfg()
        if b.get('want') is None:
            cfg['overrides'].pop(e, None)
            why = 'вернули к расписанию'
        else:
            want = bool(b['want'])
            mins = b.get('minutes')
            until = None
            if b.get('until'):  # 'HH:MM' next occurrence
                if not TIME_RE.match(str(b['until'])):
                    raise Bad('Время в формате ЧЧ:ММ')
                now = datetime.datetime.now(TZ)
                h, m = map(int, b['until'].split(':'))
                d = now.replace(hour=h, minute=m, second=0, microsecond=0)
                if d <= now:
                    d += datetime.timedelta(days=1)
                until = int(d.timestamp())
            elif mins:
                until = int(time.time() + max(1, min(int(mins), 7 * 1440)) * 60)
            cfg['overrides'][e] = {'want': want, 'until': until, 'at': int(time.time())}
            why = ('открыть' if want else 'закрыть') + ' вручную'
        jsave(VAR / 'config.json', cfg)
        event('manual', e, why, 'страница')
    tick('страница')


ROUTES = {'settings': api_settings, 'schedule': api_schedule,
          'schedule/delete': api_schedule_delete, 'override': api_override}
STATIC = {'': ('index.html', 'text/html; charset=utf-8'), 'app.js': ('app.js', 'application/javascript; charset=utf-8'),
          'app.css': ('app.css', 'text/css; charset=utf-8'), 'releases.json': ('releases.json', 'application/json; charset=utf-8')}


class H(BaseHTTPRequestHandler):
    server_version = 'gatekeeper'
    sys_version = ''

    def log_message(self, fmt, *a):
        pass

    def ip(self):
        return self.headers.get('X-Real-IP') or self.client_address[0]

    def cookie(self):
        for part in (self.headers.get('Cookie') or '').split(';'):
            k, _, v = part.strip().partition('=')
            if k == 'gk':
                return v
        return ''

    def send(self, code, body, ctype='application/json; charset=utf-8', extra=()):
        if not isinstance(body, bytes):
            body = json.dumps(body, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header('Content-Type', ctype)
        self.send_header('Content-Length', str(len(body)))
        self.send_header('Cache-Control', 'no-store')
        self.send_header('X-Frame-Options', 'DENY')
        self.send_header('X-Content-Type-Options', 'nosniff')
        self.send_header('Referrer-Policy', 'no-referrer')
        self.send_header('X-Robots-Tag', 'noindex, nofollow')
        self.send_header('Content-Security-Policy', "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
        for k, v in extra:
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def path_rel(self):
        return self.path.split('?', 1)[0].lstrip('/')

    def do_GET(self):
        p = self.path_rel()
        if p in STATIC:
            f, ct = STATIC[p]
            return self.send(200, (APP / f).read_bytes(), ct)
        if p == 'api/me':
            return self.send(200, {'auth': valid_session(self.cookie())})
        if p == 'api/state':
            if not valid_session(self.cookie()):
                return self.send(401, {'error': 'Нужно войти'})
            try:
                return self.send(200, api_state())
            except Exception as ex:
                return self.send(502, {'error': f'Панель управления не ответила: {ex}'})
        return self.send(404, {'error': 'not found'})

    def do_POST(self):
        p = self.path_rel()
        # CSRF: own header + same origin (cookie is SameSite=Strict too)
        if self.headers.get('X-GK') != '1' or (SET['origin'] and self.headers.get('Origin') not in (None, SET['origin'])):
            return self.send(403, {'error': 'forbidden'})
        try:
            n = int(self.headers.get('Content-Length') or 0)
            b = json.loads(self.rfile.read(min(n, 65536)) or b'{}')
            if not isinstance(b, dict):
                raise ValueError
        except ValueError:
            return self.send(400, {'error': 'bad json'})
        if p == 'api/login':
            ip = self.ip()
            if locked_out(ip):
                return self.send(429, {'error': 'Слишком много попыток, подождите 15 минут'})
            if not check_pw(str(b.get('password', ''))):
                FAILS.setdefault(ip, []).append(time.time())
                event('login-fail', '', ip, 'страница')
                time.sleep(1)
                return self.send(401, {'error': 'Неверный пароль'})
            FAILS.pop(ip, None)
            event('login', '', ip, 'страница')
            tok = new_session()
            return self.send(200, {'ok': True}, extra=[('Set-Cookie', f'gk={tok}; Path={BASE}; Max-Age={SESSION_TTL}; HttpOnly; Secure; SameSite=Strict')])
        if p == 'api/logout':
            drop_session(self.cookie())
            return self.send(200, {'ok': True}, extra=[('Set-Cookie', f'gk=; Path={BASE}; Max-Age=0; HttpOnly; Secure; SameSite=Strict')])
        if not p.startswith('api/') or p[4:] not in ROUTES:
            return self.send(404, {'error': 'not found'})
        if not valid_session(self.cookie()):
            return self.send(401, {'error': 'Нужно войти'})
        try:
            ROUTES[p[4:]](b)
            return self.send(200, {'ok': True})
        except Bad as ex:
            return self.send(400, {'error': str(ex)})
        except Exception as ex:
            traceback.print_exc()
            return self.send(502, {'error': f'Ошибка: {ex}'})


def main():
    cmd = sys.argv[1] if len(sys.argv) > 1 else 'serve'
    if cmd == 'set-password':
        pw = sys.stdin.readline().rstrip('\n')
        if len(pw) < 12:
            sys.exit('password too short')
        salt = secrets.token_bytes(16)
        jsave(ETC / 'auth.json', {'salt': salt.hex(), 'hash': hash_pw(pw, salt)})
        jsave(VAR / 'sessions.json', {})  # log everybody out
        print('password set')
        return
    if cmd == 'tick':
        tick('вручную')
        return
    if cmd == 'health':
        r = health()
        print(json.dumps(r, ensure_ascii=False))
        sys.exit(0 if r['ok'] else 1)
    try:
        top = json.loads((APP / 'releases.json').read_text())[0]['version']
        if top != VERSION:
            print(f'WARNING: VERSION {VERSION} != releases.json {top}', flush=True)
    except Exception as ex:
        print(f'WARNING: releases.json: {ex}', flush=True)
    threading.Thread(target=scheduler, daemon=True).start()
    srv = ThreadingHTTPServer((SET['listen'], int(SET['port'])), H)
    srv.daemon_threads = True
    print(f'GateKeeper {VERSION} listening {SET["listen"]}:{SET["port"]}', flush=True)
    srv.serve_forever()


if __name__ == '__main__':
    main()
