'use strict';
(() => {
const $ = s => document.querySelector(s);
const DAYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'];
const DAY_RU = { mon: 'Пн', tue: 'Вт', wed: 'Ср', thu: 'Чт', fri: 'Пт', sat: 'Сб', sun: 'Вс' };
let S = null, openMenu = null, editing = null, timer = null;

function el(tag, attrs, ...kids) {
	const e = document.createElement(tag);
	for (const [k, v] of Object.entries(attrs || {})) {
		if (v == null || v === false) continue;
		if (k === 'class') e.className = v;
		else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
		else e.setAttribute(k, v === true ? '' : v);
	}
	for (const k of kids.flat()) if (k != null && k !== false) e.append(k instanceof Node ? k : String(k));
	return e;
}

async function call(path, body) {
	const opt = body === undefined ? {} : {
		method: 'POST', headers: { 'Content-Type': 'application/json', 'X-GK': '1' }, body: JSON.stringify(body)
	};
	const r = await fetch(path, { credentials: 'same-origin', ...opt });
	let d = {};
	try { d = await r.json(); } catch (e) { /* empty */ }
	if (r.status === 401 && path !== 'api/login') { showLogin(); throw new Error(d.error || 'Нужно войти'); }
	if (!r.ok) throw new Error(d.error || ('HTTP ' + r.status));
	return d;
}

/* ---------- login ---------- */
function showLogin() {
	clearInterval(timer);
	$('#app').hidden = true; $('#login').hidden = false; $('#pw').focus();
}
$('#login-form').addEventListener('submit', async ev => {
	ev.preventDefault();
	const btn = ev.target.querySelector('button'); btn.disabled = true; $('#login-err').textContent = '';
	try {
		await call('api/login', { password: $('#pw').value });
		$('#pw').value = ''; start();
	} catch (e) { $('#login-err').textContent = e.message; }
	btn.disabled = false;
});
$('#logout').addEventListener('click', async () => { await call('api/logout', {}).catch(() => {}); showLogin(); });

/* ---------- formatting ---------- */
function ago(ts) {
	if (!ts) return 'не подключался';
	const m = Math.round((S.now - ts) / 60);
	if (m < 2) return 'в сети сейчас';
	if (m < 60) return `был ${m} мин назад`;
	const h = Math.round(m / 60);
	if (h < 24) return `был ${h} ч назад`;
	return 'был ' + new Date(ts * 1000).toLocaleDateString('ru-RU', { day: '2-digit', month: '2-digit', timeZone: 'Europe/Moscow' });
}
function hm(ts) {
	return new Date(ts * 1000).toLocaleString('ru-RU', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23', timeZone: 'Europe/Moscow' });
}
function stamp(ts) {
	const d = new Date(ts * 1000), n = new Date(S.now * 1000);
	const day = x => x.toLocaleDateString('ru-RU', { timeZone: 'Europe/Moscow' });
	return (day(d) === day(n) ? 'сегодня ' : d.toLocaleDateString('ru-RU', { day: '2-digit', month: '2-digit', timeZone: 'Europe/Moscow' }) + ' ') + hm(ts);
}
function daysText(days) {
	const k = DAYS.filter(d => days.includes(d)).join(',');
	if (k === DAYS.join(',')) return 'каждый день';
	if (k === 'mon,tue,wed,thu,fri') return 'будни';
	if (k === 'sat,sun') return 'выходные';
	return DAYS.filter(d => days.includes(d)).map(d => DAY_RU[d]).join(', ');
}

/* ---------- render ---------- */
function render() {
	const n = $('#notice'); n.textContent = S.notice || ''; n.hidden = !S.notice;
	const v = $('#ver'); v.textContent = 'v' + S.version; v.hidden = !S.version;
	const g = $('#global');
	g.replaceChildren(el('span', { class: 'dot ' + (S.enabled ? 'ok' : 'bad') }), S.enabled ? 'Все расписания: работают' : 'Все расписания: выключены');
	$('#global-note').hidden = S.enabled;
	renderClients(); renderSchedules(); renderEvents();
}

function clientState(c) {
	if (c.want === false) return el('span', { class: 'bad' }, 'доступ ' + (c.why.startsWith('закрыт') ? c.why : 'закрыт: ' + c.why));
	if (c.want === true) return el('span', { class: 'ok' }, 'доступ ' + c.why);
	if (!c.enable) return el('span', { class: 'warn' }, 'выключен в панели');
	return el('span', null, 'доступ открыт');
}

function renderClients() {
	const q = $('#q').value.trim().toLowerCase(), svc = $('#show-service').checked;
	const box = $('#clients'); box.replaceChildren();
	const byId = Object.fromEntries(S.schedules.map(s => [s.id, s]));
	const groups = {};
	for (const c of S.clients) {
		if (c.service && !svc) continue;
		if (q && !(c.email + ' ' + c.comment + ' ' + c.group).toLowerCase().includes(q)) continue;
		(groups[c.service ? 'Служебные' : (c.group || 'Без группы')] ||= []).push(c);
	}
	const order = Object.keys(groups).sort((a, b) => (a === 'Family' ? -1 : b === 'Family' ? 1 : 0) || (a === 'Служебные') - (b === 'Служебные') || (a === 'Без группы') - (b === 'Без группы') || a.localeCompare(b));
	if (!order.length) box.append(el('p', { class: 'empty' }, 'Никого не нашлось'));
	for (const name of order) {
		const rows = el('div', { class: 'card rows' });
		for (const c of groups[name].sort((a, b) => a.email.localeCompare(b.email))) rows.append(clientRow(c, byId));
		box.append(el('div', { class: 'group' }, el('h3', null, name), rows));
	}
}

function clientRow(c, byId) {
	const on = c.enable;
	const dot = el('span', { class: 'dot ' + (c.want === false || !on ? 'bad' : 'ok'), title: on ? 'включён в панели' : 'выключен в панели' });
	const chips = el('span', { class: 'chips' }, c.schedules.map(id => byId[id] && el('span', { class: 'chip' + (byId[id].active ? ' act' : '') }, byId[id].name)));
	const info = el('div', null,
		el('div', { class: 'name' }, c.email, c.comment ? el('small', null, c.comment) : null, chips),
		el('div', { class: 'sub' }, clientState(c), ' · ', ago(c.lastOnline), c.fail ? el('span', { class: 'bad' }, ` · ошибка переключения (${c.fail})`) : null));
	const acts = el('div', { class: 'acts' });
	const row = el('div', { class: 'row' }, dot, info, acts);
	if (c.service) { acts.append(el('span', { class: 'chip' }, 'не управляется')); return row; }
	const menu = (want) => {
		const m = el('div', { class: 'menu' }, el('span', null, want ? 'Включить:' : 'Выключить:'));
		const opts = [['на 1 час', { minutes: 60 }], ['на 3 часа', { minutes: 180 }]];
		if (!want) opts.push(['до 07:00', { until: '07:00' }]);
		opts.push([want ? 'пока не выключу' : 'пока не включу', {}]);
		for (const [label, extra] of opts)
			m.append(el('button', { class: 'btn sm ' + (want ? 'on' : 'off'), type: 'button', onclick: ev => act(ev.currentTarget, { email: c.email, want, ...extra }) }, label));
		return m;
	};
	const toggle = (want) => {
		if (openMenu && openMenu.row === row && openMenu.want === want) { openMenu.el.remove(); openMenu = null; return; }
		if (openMenu) openMenu.el.remove();
		const m = menu(want); row.append(m); openMenu = { row, want, el: m, email: c.email };
	};
	if (c.override) acts.append(el('button', { class: 'btn sm', type: 'button', title: 'Снять ручной режим', onclick: ev => act(ev.currentTarget, { email: c.email, want: null }) }, '↺ По расписанию'));
	const effectiveOff = c.want === false || (!on && c.want !== true);
	acts.append(effectiveOff
		? el('button', { class: 'btn sm on', type: 'button', onclick: () => toggle(true) }, '▶ Включить')
		: el('button', { class: 'btn sm off', type: 'button', onclick: () => toggle(false) }, '⏻ Выключить'));
	if (openMenu && openMenu.email === c.email) { const m = menu(openMenu.want); row.append(m); openMenu = { row, want: openMenu.want, el: m, email: c.email }; }
	return row;
}

async function act(btn, body) {
	btn.disabled = true;
	try { await call('api/override', body); openMenu = null; await load(); }
	catch (e) { alert(e.message); btn.disabled = false; }
}

function renderSchedules() {
	const box = $('#schedules'); box.replaceChildren();
	if (!S.schedules.length) box.append(el('p', { class: 'empty' }, 'Расписаний пока нет.'));
	for (const s of S.schedules) {
		box.append(el('div', { class: 'card sched' },
			el('div', { class: 't' }, el('span', { class: 'dot ' + (!s.enabled || !S.enabled ? 'mut' : s.active ? 'ok' : 'idle') }), s.name,
				!s.enabled ? el('span', { class: 'chip' }, 'отключено')
					: !S.enabled ? el('span', { class: 'chip' }, 'ждёт общего включения')
					: s.active ? el('span', { class: 'chip run' }, `работает до ${s.to}`)
					: el('span', { class: 'chip' }, `начнёт в ${s.from}`)),
			el('button', { class: 'btn sm', type: 'button', onclick: () => openEditor(s) }, 'Изменить'),
			el('div', { class: 'w' }, `Доступ закрыт ${daysText(s.days)} с ${s.from} до ${s.to}`),
			el('div', { class: 'cl' }, s.clients.length ? s.clients.map(e => el('span', { class: 'chip' }, e)) : el('span', { class: 'chip' }, 'нет клиентов'))));
	}
}

const ICON = { off: '⛔', on: '✅', error: '⚠️', manual: '✋', expired: '⏱', edit: '✏️', settings: '⚙️', login: '🔑', 'login-fail': '🚫' };
const WORD = { off: 'доступ закрыт', on: 'доступ открыт', error: 'ошибка', manual: 'вручную', expired: '', edit: '', settings: '', login: 'вход', 'login-fail': 'неверный пароль' };
function renderEvents() {
	const box = $('#events'); box.replaceChildren();
	if (!S.events.length) box.append(el('li', { class: 'empty' }, 'Пока пусто'));
	for (const e of S.events) {
		const what = [e.email, WORD[e.kind], e.why].filter(Boolean).join(' — ');
		box.append(el('li', null, el('span', { class: 'tm' }, stamp(e.t)), el('span', null, ICON[e.kind] || '•'),
			el('span', null, what, e.by ? el('span', { class: 'by' }, ` (${e.by})`) : null)));
	}
}

/* ---------- editor ---------- */
const dlg = $('#editor');
function openEditor(s) {
	editing = s || null;
	$('#ed-title').textContent = s ? 'Расписание' : 'Новое расписание';
	$('#ed-name').value = s ? s.name : '';
	setTime('from', s ? s.from : '23:00');
	setTime('to', s ? s.to : '07:00');
	$('#ed-enabled').checked = s ? s.enabled !== false : true;
	$('#ed-delete').hidden = !s;
	$('#ed-global').hidden = S.enabled;
	$('#ed-err').textContent = '';
	$('#ed-q').value = '';
	setDays(s ? s.days : ['sun', 'mon', 'tue', 'wed', 'thu']);
	renderPick(new Set(s ? s.clients : []));
	dlg.showModal();
	$('#ed-name').focus();
}
const pad = n => String(n).padStart(2, '0');
for (const k of ['from', 'to']) {
	for (let h = 0; h < 24; h++) $(`#ed-${k}-h`).append(el('option', { value: pad(h) }, pad(h)));
	for (let m = 0; m < 60; m += 5) $(`#ed-${k}-m`).append(el('option', { value: pad(m) }, pad(m)));
}
function setTime(k, v) {
	const [h, m] = v.split(':');
	$(`#ed-${k}-h`).value = h;
	const ms = $(`#ed-${k}-m`);
	if (![...ms.options].some(o => o.value === m)) ms.append(el('option', { value: m }, m));
	ms.value = m;
}
const getTime = k => $(`#ed-${k}-h`).value + ':' + $(`#ed-${k}-m`).value;
function setDays(days) {
	const box = $('#ed-days'); box.replaceChildren();
	for (const d of DAYS) box.append(el('button', { type: 'button', 'aria-pressed': String(days.includes(d)), 'data-d': d,
		onclick: ev => ev.currentTarget.setAttribute('aria-pressed', String(ev.currentTarget.getAttribute('aria-pressed') !== 'true')) }, DAY_RU[d]));
}
document.querySelectorAll('.quick [data-days]').forEach(b => b.addEventListener('click', () => setDays(b.dataset.days.split(','))));
function picked() { return new Set([...document.querySelectorAll('#ed-clients input:checked')].map(i => i.value)); }
function renderPick(sel) {
	const q = $('#ed-q').value.trim().toLowerCase(), box = $('#ed-clients'); box.replaceChildren();
	const groups = {};
	for (const c of S.clients) if (!c.service && (!q || c.email.toLowerCase().includes(q) || sel.has(c.email))) (groups[c.group || 'Без группы'] ||= []).push(c);
	const order = Object.keys(groups).sort((a, b) => (a === 'Family' ? -1 : b === 'Family' ? 1 : a.localeCompare(b)));
	for (const g of order) {
		box.append(el('div', { class: 'g' }, g));
		for (const c of groups[g].sort((a, b) => a.email.localeCompare(b.email)))
			box.append(el('label', null, el('input', { type: 'checkbox', value: c.email, checked: sel.has(c.email) }), c.email));
	}
}
$('#ed-q').addEventListener('input', () => renderPick(picked()));
$('#ed-cancel').addEventListener('click', () => dlg.close());
$('#ed-form').addEventListener('submit', async ev => {
	ev.preventDefault();
	const body = {
		id: editing ? editing.id : undefined, name: $('#ed-name').value.trim(),
		days: [...document.querySelectorAll('#ed-days [aria-pressed=true]')].map(b => b.dataset.d),
		from: getTime('from'), to: getTime('to'), enabled: $('#ed-enabled').checked, clients: [...picked()]
	};
	$('#ed-save').disabled = true;
	try { await call('api/schedule', body); dlg.close(); await load(); }
	catch (e) { $('#ed-err').textContent = e.message; }
	$('#ed-save').disabled = false;
});
$('#ed-delete').addEventListener('click', async () => {
	if (!editing || !confirm(`Удалить расписание «${editing.name}»? Клиенты, которых оно выключило, включатся.`)) return;
	try { await call('api/schedule/delete', { id: editing.id }); dlg.close(); await load(); }
	catch (e) { $('#ed-err').textContent = e.message; }
});
$('#add-schedule').addEventListener('click', () => openEditor(null));

/* ---------- global switch, tabs ---------- */
$('#global').addEventListener('click', async () => {
	const want = !S.enabled;
	if (!confirm(want ? 'Включить все расписания? Клиенты начнут выключаться по времени.' : 'Выключить все расписания? Клиенты, выключенные расписанием, включатся. Ручные переключения останутся.')) return;
	try { await call('api/settings', { enabled: want }); await load(); } catch (e) { alert(e.message); }
});
document.querySelectorAll('.tabs [data-tab]').forEach(b => b.addEventListener('click', () => {
	document.querySelectorAll('.tabs [data-tab]').forEach(x => x.setAttribute('aria-selected', String(x === b)));
	document.querySelectorAll('.tab').forEach(t => { t.hidden = t.id !== 'tab-' + b.dataset.tab; });
}));
$('#q').addEventListener('input', renderClients);
$('#show-service').addEventListener('change', renderClients);

/* ---------- release notes ---------- */
const notes = $('#notes');
$('#ver').addEventListener('click', async () => {
	const box = $('#notes-list'); box.replaceChildren(el('p', { class: 'hint' }, 'Загрузка…')); notes.showModal();
	try {
		const r = await fetch('releases.json', { cache: 'no-store' }); const list = await r.json();
		box.replaceChildren();
		if (list[0] && S && list[0].version !== S.version)
			box.append(el('p', { class: 'note warn sm' }, `Служба работает на v${S.version}, а заметки уже про v${list[0].version}: обновление выложено не полностью.`));
		for (const rel of list) {
			const d = new Date(rel.date + 'T12:00:00Z').toLocaleDateString('ru-RU', { day: 'numeric', month: 'long', year: 'numeric' });
			box.append(el('section', { class: 'rel' },
				el('h3', null, 'v' + rel.version, el('span', { class: 'when' }, d), S && rel.version === S.version ? el('span', { class: 'chip run' }, 'установлена') : null),
				el('ul', null, rel.notes.map(n => el('li', null, n)))));
		}
	} catch (e) { box.replaceChildren(el('p', { class: 'err' }, 'Не удалось загрузить заметки: ' + e.message)); }
});
$('#notes-close').addEventListener('click', () => notes.close());

/* ---------- load ---------- */
async function load() {
	try {
		S = await call('api/state');
		$('#load-err').hidden = true;
		render();
	} catch (e) {
		if ($('#app').hidden) return;
		$('#load-err').textContent = e.message; $('#load-err').hidden = false;
	}
}
function start() {
	$('#login').hidden = true; $('#app').hidden = false;
	load();
	clearInterval(timer);
	timer = setInterval(() => { if (!dlg.open && !notes.open && !openMenu) load(); }, 30000);
}
call('api/me').then(d => d.auth ? start() : showLogin()).catch(showLogin);
})();
