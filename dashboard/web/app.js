'use strict';
/* Runner Dashboard client. No framework, no external files: everything is served by the Go binary. */

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
const store = {
  get(k, d) { try { const v = localStorage.getItem('ghr.' + k); return v === null ? d : JSON.parse(v); } catch { return d; } },
  set(k, v) { try { localStorage.setItem('ghr.' + k, JSON.stringify(v)); } catch { /* private mode */ } },
};

const S = {
  me: null, ov: null, usage: null, tab: 'overview',
  usageDays: store.get('usageDays', 30), usageHosted: store.get('usageHosted', false),
  scaleTo: null, pollTimer: null, usageTimer: null, taskES: null, taskId: null,
  failures: 0,
};

/* ---------- API ---------- */
async function api(path, { method = 'GET', body } = {}) {
  const opt = { method, credentials: 'same-origin', headers: { 'X-GHR': '1' } };
  if (body !== undefined) { opt.headers['Content-Type'] = 'application/json'; opt.body = JSON.stringify(body); }
  const r = await fetch(path, opt);
  if (r.status === 401 && !path.startsWith('/api/login')) { showLogin(); throw new Error('Please sign in again'); }
  const ct = r.headers.get('content-type') || '';
  const data = ct.includes('json') ? await r.json() : await r.text();
  if (!r.ok) throw new Error((data && data.error) || r.statusText || 'Request failed');
  return data;
}

/* ---------- formatting ---------- */
const pad = (n) => String(n).padStart(2, '0');
function fmtMin(sec) {
  const m = (sec || 0) / 60;
  if (m < 10) return m.toFixed(1);
  if (m < 1000) return Math.round(m).toString();
  return Math.round(m).toLocaleString();
}
function fmtHM(sec) {
  sec = Math.max(0, Math.round(sec || 0));
  const h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60;
  if (h) return `${h}h ${pad(m)}m`;
  if (m) return `${m}m ${pad(s)}s`;
  return `${s}s`;
}
function fmtBytes(b) {
  if (!b) return '0';
  const u = ['B', 'KB', 'MB', 'GB', 'TB']; let i = 0;
  while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; }
  return `${b.toFixed(b >= 10 || i === 0 ? 0 : 1)} ${u[i]}`;
}
function ago(t) {
  if (!t) return '—';
  const d = (Date.now() - new Date(t).getTime()) / 1000;
  if (d < 0) return 'just now';
  if (d < 60) return `${Math.floor(d)}s ago`;
  if (d < 3600) return `${Math.floor(d / 60)}m ago`;
  if (d < 86400) return `${Math.floor(d / 3600)}h ago`;
  return `${Math.floor(d / 86400)}d ago`;
}
const validTime = (t) => t && !String(t).startsWith('0001');
function fmtTime(sec) { const d = new Date(sec * 1000); return `${d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })} ${pad(d.getHours())}:${pad(d.getMinutes())}`; }
function uptime(started) { return validTime(started) ? fmtHM((Date.now() - new Date(started)) / 1000) : '—'; }
const pct = (a, b) => (b > 0 ? Math.min(100, (a / b) * 100) : 0);
const STATE_LABEL = { busy: 'Busy', idle: 'Idle', connecting: 'Connecting', restarting: 'Restarting', stopped: 'Stopped', absent: 'Not created' };

/* ---------- UI helpers ---------- */
function toast(msg, type = 'info', ms = 4200) {
  const el = document.createElement('div');
  el.className = `toast ${type}`; el.textContent = msg;
  $('#toasts').append(el);
  setTimeout(() => el.remove(), ms);
}
function confirmBox(title, html, okLabel = 'Confirm', danger = false) {
  return new Promise((resolve) => {
    $('#modal-title').textContent = title;
    $('#modal-body').innerHTML = html;
    const ok = $('#modal-ok'), cancel = $('#modal-cancel'), modal = $('#modal');
    ok.textContent = okLabel; ok.className = danger ? 'btn danger' : 'btn primary';
    modal.classList.remove('hidden'); ok.focus();
    const done = (v) => { modal.classList.add('hidden'); ok.onclick = cancel.onclick = modal.onclick = null; document.removeEventListener('keydown', onKey); resolve(v); };
    const onKey = (e) => { if (e.key === 'Escape') done(false); };
    ok.onclick = () => done(true); cancel.onclick = () => done(false);
    modal.onclick = (e) => { if (e.target === modal) done(false); };
    document.addEventListener('keydown', onKey);
  });
}
function setLive(state) { const el = $('#live'); el.className = 'live' + (state === 'ok' ? '' : ' ' + state); el.querySelector('span').textContent = state === 'ok' ? 'live' : state === 'stale' ? 'retrying' : 'offline'; }

/* ---------- theme ---------- */
function applyTheme(t) {
  const theme = t || (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark');
  document.documentElement.dataset.theme = theme;
  $('meta[name="theme-color"]').content = theme === 'light' ? '#f4f6fb' : '#0b1020';
}
applyTheme(store.get('theme', null));

/* ---------- auth ---------- */
function showLogin() {
  stopTimers();
  S.challenge = null;
  $('#boot').classList.add('hidden'); $('#app').classList.add('hidden'); $('#login').classList.remove('hidden');
  $('#login-2fa-form').classList.add('hidden'); $('#login-form').classList.remove('hidden');
  setTimeout(() => $('#login-form [name=username]').focus(), 50);
}
function showCodeStep(challenge) {
  S.challenge = challenge;
  $('#login-form').classList.add('hidden'); $('#login-2fa-form').classList.remove('hidden');
  $('#login-2fa-error').textContent = ''; $('#login-2fa-form [name=code]').value = '';
  setTimeout(() => $('#login-2fa-form [name=code]').focus(), 50);
}
/* Two-factor is required by the administrator but not set up yet: only Settings works. */
const needsSetup = () => !!(S.me && S.me.twofa && S.me.twofa.required && !S.me.twofa.enabled);
async function showApp() {
  $('#boot').classList.add('hidden'); $('#login').classList.add('hidden'); $('#app').classList.remove('hidden');
  $('#org-badge').textContent = S.me.org || '';
  selectTab(needsSetup() ? 'settings' : (location.hash.slice(1) || store.get('tab', 'overview')));
  if (needsSetup()) { toast('Set up two-factor sign-in to continue.', 'warn', 8000); return; }
  await refreshOverview();
  startPolling();
}
$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const f = e.target, btn = f.querySelector('button');
  $('#login-error').textContent = ''; btn.disabled = true; btn.textContent = 'Signing in…';
  try {
    const r = await api('/api/login', { method: 'POST', body: { username: f.username.value.trim(), password: f.password.value } });
    f.password.value = '';
    if (r.needs2fa) { showCodeStep(r.challenge); return; }
    S.me = await api('/api/me');
    showApp();
  } catch (err) {
    $('#login-error').textContent = err.message;
  } finally { btn.disabled = false; btn.textContent = 'Sign in'; }
});
$('#login-2fa-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const f = e.target, btn = f.querySelector('button[type=submit]');
  $('#login-2fa-error').textContent = ''; btn.disabled = true; btn.textContent = 'Checking…';
  try {
    await api('/api/login/2fa', { method: 'POST', body: { challenge: S.challenge, code: f.code.value } });
    f.code.value = '';
    S.me = await api('/api/me');
    showApp();
  } catch (err) {
    $('#login-2fa-error').textContent = err.message;
    if (/expired/.test(err.message)) setTimeout(showLogin, 1500);
  } finally { btn.disabled = false; btn.textContent = 'Verify'; }
});
$('#login-2fa-back').addEventListener('click', showLogin);
$('#logout-btn').addEventListener('click', async () => {
  try { await api('/api/logout', { method: 'POST' }); } catch { /* ignore */ }
  closeLogs(); showLogin();
});
$('#theme-btn').addEventListener('click', () => {
  const next = document.documentElement.dataset.theme === 'light' ? 'dark' : 'light';
  store.set('theme', next); applyTheme(next);
  if (S.tab === 'usage' && S.usage) renderUsage();
});

/* ---------- tabs + polling ---------- */
function selectTab(tab) {
  if (needsSetup()) tab = 'settings';
  if (!document.getElementById('tab-' + tab)) tab = 'overview';
  S.tab = tab; store.set('tab', tab);
  if (location.hash.slice(1) !== tab) history.replaceState(null, '', '#' + tab);
  $$('#tabs button').forEach((b) => b.classList.toggle('active', b.dataset.tab === tab));
  $$('.tab').forEach((s) => s.classList.toggle('active', s.id === 'tab-' + tab));
  if (tab === 'usage') loadUsage();
  if (tab === 'activity') loadAudit();
  if (tab === 'settings') renderSettings();
  if (tab === 'logs') { fillLogServices(); if (!S.logES) openLogs(); }
  if (tab !== 'logs') closeLogs();
  window.scrollTo({ top: 0 });
}
$('#tabs').addEventListener('click', (e) => { const b = e.target.closest('button[data-tab]'); if (b) selectTab(b.dataset.tab); });
addEventListener('hashchange', () => selectTab(location.hash.slice(1)));

function stopTimers() { clearTimeout(S.pollTimer); clearInterval(S.usageTimer); S.pollTimer = null; }
function startPolling() {
  clearTimeout(S.pollTimer);
  const tick = async () => {
    if (!document.hidden && ['overview', 'runners', 'logs'].includes(S.tab)) await refreshOverview();
    S.pollTimer = setTimeout(tick, S.failures ? 10000 : 5000);
  };
  S.pollTimer = setTimeout(tick, 5000);
  clearInterval(S.usageTimer);
  S.usageTimer = setInterval(() => { if (!document.hidden && S.tab === 'usage') loadUsage(true); }, 60000);
}
document.addEventListener('visibilitychange', () => { if (!document.hidden && S.me) refreshOverview(); });
setInterval(() => $$('[data-since]').forEach((el) => { el.textContent = fmtHM((Date.now() - new Date(el.dataset.since)) / 1000); }), 1000);

async function refreshOverview() {
  try {
    S.ov = await api('/api/overview');
    S.failures = 0; setLive('ok');
    renderOverview(); renderRunners(); fillLogServices();
    if (S.tab === 'logs' && S.logNeedsOpen) openLogs();
    syncTaskStream();
  } catch (err) {
    S.failures++; setLive(S.failures > 2 ? 'down' : 'stale');
    if (!S.ov) $('#tab-overview').innerHTML = `<div class="alert bad"><div class="grow">${esc(err.message)}</div></div>`;
  }
}

/* ---------- overview ---------- */
$('#tab-overview').addEventListener('click', async (e) => {
  const hide = e.target.closest('[data-hide-alert]'), show = e.target.closest('[data-show-alerts]');
  if (!hide && !show) return;
  e.preventDefault();
  try {
    if (hide) { await api('/api/alerts/hide', { method: 'POST', body: { key: hide.dataset.hideAlert, hours: 24 } }); toast('Hidden for 24 hours. It comes back if the problem returns.', 'ok'); }
    else await Promise.all((S.ov.alerts || []).filter((a) => a.hiddenUntil).map((a) => api('/api/alerts/hide', { method: 'POST', body: { key: a.key, hours: 0 } })));
  } catch (err) { toast(err.message, 'bad', 7000); }
  refreshOverview();
});
function alerts(ov) {
  let h = '';
  (ov.alerts || []).filter((a) => !a.hiddenUntil).forEach((a) => { h += `<div class="alert bad"><div class="grow"><strong>${esc(a.title)}</strong><div class="alert-text">${esc(a.text)}</div></div><div class="alert-side"><span class="muted nowrap">${ago(a.since * 1000)}</span><button class="btn small" data-hide-alert="${esc(a.key)}" title="Hide this banner for 24 hours">Hide 24h</button></div></div>`; });
  const hid = (ov.alerts || []).filter((a) => a.hiddenUntil).length;
  if (hid) h += `<div class="muted" style="margin:4px 2px 8px;font-size:.85rem">${hid} alert${hid > 1 ? 's' : ''} hidden for now · <a href="#" data-show-alerts>show</a></div>`;
  if (ov.dockerError) h += `<div class="alert bad"><strong>Docker</strong><div class="grow">${esc(ov.dockerError)}</div></div>`;
  if (ov.githubError) h += `<div class="alert warn"><strong>GitHub</strong><div class="grow">${esc(ov.githubError)}</div></div>`;
  if (ov.task && !ov.task.done) h += `<div class="alert info"><strong>Running</strong><div class="grow">${esc(taskTitle(ov.task))} · started ${ago(ov.task.started)} by ${esc(ov.task.user)}</div><a href="#runners">View</a></div>`;
  return h;
}
function kpi(label, value, sub, cls = '') {
  return `<div class="kpi ${cls}"><div class="label">${label}</div><div class="value">${value}</div><div class="sub">${sub}</div></div>`;
}
// "owner/repo" of a job, linked to its run on GitHub when known (from the job-started hook).
function repoLink(repo, url) {
  if (!repo) return '';
  const name = esc(repo.split('/').pop());
  return /^https:\/\//.test(url || '') ? `<a href="${esc(url)}" target="_blank" rel="noopener" title="${esc(repo)}: open the run on GitHub">${name}</a>` : `<span title="${esc(repo)}">${name}</span>`;
}
function renderOverview() {
  const ov = S.ov, s = ov.summary, h = ov.host, u = ov.usage;
  const memUsed = h.memTotal - h.memAvail, diskUsed = h.diskTotal - h.diskFree;
  const loadPct = pct(h.load1, h.cpus);
  const rows = ov.pairs.filter((p) => p.state !== 'absent' || p.configured).map((p) => {
    const job = p.job && p.job.current
      ? `<span class="nowrap">▶ ${p.job.repo ? `${repoLink(p.job.repo, p.job.runUrl)} · ` : ''}${esc(p.job.current)} · <span data-since="${esc(p.job.currentFrom)}"></span></span>`
      : p.state === 'stopped' ? 'Not taking jobs' : p.job && p.job.last ? `Last: ${p.job.lastRepo ? `${repoLink(p.job.lastRepo, p.job.lastRunUrl)} · ` : ''}${esc(p.job.last)} · ${esc(p.job.lastResult)} · ${ago(p.job.lastAt)}` : (p.runner ? `Up ${uptime(p.runner.startedAt)}` : 'Not created');
    return `<div class="row"><span class="pill ${p.state}">${STATE_LABEL[p.state] || p.state}</span>
      <div class="main"><div class="title">${esc(p.name)}</div><div class="meta">${job}</div></div>
      <a class="btn sm" href="#runners">Manage</a></div>`;
  }).join('');
  $('#tab-overview').innerHTML = `
    ${alerts(ov)}
    <div class="section-title"><h2>Runners</h2><span class="muted">${s.configured} configured · ${s.defined} max</span></div>
    <div class="kpis">
      ${kpi('Running', `${s.running}<small>/ ${s.present || s.configured}</small>`, `${s.idle} idle, ready for jobs`, 'k-ok')}
      ${kpi('Busy now', s.busy, s.busy ? 'running jobs' : 'no job running', 'k-busy')}
      ${kpi('Stopped', s.stopped, s.stopped ? 'not taking jobs' : 'all good', s.stopped ? 'k-bad' : 'k-off')}
      ${kpi('GitHub', `${s.online}<small>online</small>`, s.offline ? `${s.offline} offline` : ov.githubError ? 'status unavailable' : 'all connected', s.offline || ov.githubError ? 'k-warn' : 'k-ok')}
    </div>
    <div class="section-title"><h2>Runner minutes</h2><a href="#usage">Details →</a></div>
    <div class="kpis">
      ${kpi('Today', `${fmtMin(u.today.seconds)}<small>min</small>`, `${u.today.jobs} jobs`)}
      ${kpi('This month', `${fmtMin(u.month.seconds)}<small>min</small>`, `${u.month.jobs} jobs`)}
      ${kpi('All time', `${fmtMin(u.all.seconds)}<small>min</small>`, `${u.all.jobs} jobs · ${fmtHM(u.all.seconds)}`)}
    </div>
    ${!ov.collector.enabled ? `<div class="alert warn" style="margin-top:10px"><div class="grow">Minute recording is off: ${esc(ov.collector.reason)}.</div></div>` : ''}
    <div class="section-title"><h2>Status</h2><span class="muted">${ov.pairs.filter((p) => p.state !== 'absent').length} pairs</span></div>
    <div class="panel"><div class="list">${rows || '<div class="empty">No runners yet. Open <a href="#runners">Runners</a> to scale up.</div>'}</div></div>
    <div class="section-title"><h2>Server</h2><span class="muted">up ${fmtHM(h.uptime)}</span></div>
    <div class="panel host">
      <div class="item"><div class="top"><span>CPU load</span><span class="muted">${h.load1.toFixed(2)} / ${h.cpus} cores</span></div><div class="bar ${loadPct > 85 ? 'hot' : ''}"><span style="width:${loadPct}%"></span></div></div>
      <div class="item"><div class="top"><span>Memory</span><span class="muted">${fmtBytes(memUsed)} / ${fmtBytes(h.memTotal)}</span></div><div class="bar ${pct(memUsed, h.memTotal) > 85 ? 'hot' : ''}"><span style="width:${pct(memUsed, h.memTotal)}%"></span></div></div>
      <div class="item"><div class="top"><span>Disk</span><span class="muted">${fmtBytes(diskUsed)} / ${fmtBytes(h.diskTotal)}</span></div><div class="bar ${pct(diskUsed, h.diskTotal) > 80 ? 'hot' : ''}"><span style="width:${pct(diskUsed, h.diskTotal)}%"></span></div></div>
    </div>`;
}

/* ---------- runners ---------- */
function taskTitle(t) { return t.kind === 'scale' ? `Scale to ${t.args[1]}` : t.kind === 'cleanup' ? 'Disk cleanup' : t.kind === 'update' ? 'Rebuild & update' : t.kind; }
function meter(label, used, limit, text) {
  const p = pct(used, limit);
  return `<div class="meter"><span>${label} · ${text}</span><div class="bar ${p > 85 ? 'hot' : ''}"><span style="width:${p}%"></span></div></div>`;
}
function ctrBlock(title, c) {
  if (!c) return `<div class="ctr"><span class="k">${title}</span><span class="muted">no container</span></div>`;
  const st = c.stats;
  const cpu = st ? `${st.cpu.toFixed(0)}%` : '—';
  const memLimit = c.memLimit || (st && st.memLimit) || 0;
  return `<div class="ctr"><span class="k">${title}</span>
      <span><span class="pill ${c.state === 'running' ? 'idle' : c.state === 'restarting' ? 'restarting' : 'stopped'}">${esc(c.state)}</span>
      ${c.health && c.state === 'running' ? `<span class="muted"> · ${esc(c.health)}</span>` : ''}<span class="muted">${c.state === 'running' ? ` · up ${uptime(c.startedAt)}` : ''}${c.restarts ? ` · ${c.restarts} restart${c.restarts === 1 ? '' : 's'}` : ''}</span></span></div>
    ${st ? `<div class="meters">${meter('CPU', st.cpu, (c.cpuLimit || 1) * 100, cpu)}${meter('Memory', st.memUsed, memLimit, `${fmtBytes(st.memUsed)} / ${fmtBytes(memLimit)}`)}</div>` : ''}`;
}
function runnerCard(p) {
  if (p.state === 'absent') {
    return `<div class="runner absent"><div class="runner-head"><h3><span class="num">${p.n}</span>${esc(p.name)}</h3><span class="pill absent">${p.configured ? 'Missing' : 'Not created'}</span></div>
      <div class="muted" style="font-size:13px">${p.configured ? 'Configured but no container. Apply the scale again to create it.' : `Scale to ${p.n} or more to add this runner.`}</div></div>`;
  }
  const j = p.job || {};
  const long = !!(S.ov.stuckHours > 0 && j.current && validTime(j.currentFrom) && (Date.now() - new Date(j.currentFrom)) / 3600e3 >= S.ov.stuckHours);
  const job = j.current
    ? `<div class="job active"><span class="muted">Running job${long ? ' <span class="pill warn">long-running</span>' : ''}</span><span class="name">${esc(j.current)}</span>${j.repo ? `<span class="repo">${repoLink(j.repo, j.runUrl)}${j.workflow ? ` · ${esc(j.workflow)}` : ''}</span>` : ''}<span>for <strong data-since="${esc(j.currentFrom)}"></strong></span></div>`
    : j.last ? `<div class="job"><span class="muted">Last job · ${ago(j.lastAt)}</span><span class="name">${esc(j.last)}</span>${j.lastRepo ? `<span class="repo">${repoLink(j.lastRepo, j.lastRunUrl)}</span>` : ''}<span><span class="pill ${(j.lastResult || '').toLowerCase() === 'succeeded' ? 'success' : 'failure'}">${esc(j.lastResult)}</span></span></div>`
      : `<div class="job"><span class="muted">${p.state === 'idle' ? 'Waiting for a job' : 'No job yet'}</span></div>`;
  const gh = p.github ? `<div class="ctr"><span class="k">GitHub</span><span><span class="pill ${p.github.status}">${esc(p.github.status)}</span> <span class="labels">${(p.github.labels || []).map((l) => `<span>${esc(l)}</span>`).join('')}</span></span></div>` : '';
  const running = p.state !== 'stopped';
  return `<div class="runner ${p.state}">
    <div class="runner-head"><h3><span class="num">${p.n}</span>${esc(p.name)}</h3><span class="pill ${p.state}">${STATE_LABEL[p.state] || p.state}</span></div>
    ${job}
    <div class="ctrs">${gh}${ctrBlock('Runner', p.runner)}${ctrBlock('Docker', p.dind)}</div>
    <div class="actions">
      ${p.state === 'busy' && j.current ? `<button class="btn sm ${long ? 'danger' : ''}" data-cancel="${p.n}" data-force="${long ? 1 : 0}" title="Cancel the GitHub Actions run this job belongs to">${long ? 'Force cancel' : 'Cancel run'}</button>` : ''}
      ${running ? `<button class="btn sm danger" data-act="stop" data-n="${p.n}">Stop</button>` : `<button class="btn sm good" data-act="start" data-n="${p.n}">Start</button>`}
      <button class="btn sm" data-act="restart" data-n="${p.n}">Restart</button>
      <button class="btn sm" data-act="restart-runner" data-n="${p.n}" title="Restart only the runner, keep Docker cache warm">Re-register</button>
      <button class="btn sm" data-logs="${esc(p.name)}">Logs</button>
    </div></div>`;
}
// Same rules as calc_limits in run.sh. shared (default): one pair may use DinD 75% / runner 35% of
// 85% of RAM, fair share (85% / pairs) when RAM is short. fixed: 85% split into MEMORY_SLOTS shares,
// 60% DinD / 40% runner, capped at 6 GB / 4 GB. RUNNER_MEMORY / DIND_MEMORY in .env win.
function parseMem(v) {
  const m = /^\s*(\d+(?:\.\d+)?)\s*([kmgt]?)i?b?\s*$/i.exec(v || '');
  if (!m) return 0;
  return Number(m[1]) * 1024 ** ({ '': 0, k: 1, m: 2, g: 3, t: 4 }[m[2].toLowerCase()]);
}
function memLimits(total, n, cfg) {
  if (!total || !n) return {};
  if (cfg.mode !== 'fixed') {
    const usable = total * 0.85;
    return { shared: true, dind: parseMem(cfg.dindMemory) || usable * 0.75, runner: parseMem(cfg.runnerMemory) || usable * 0.35, fair: usable / n };
  }
  const slots = Math.min(Math.max(1, cfg.slots || 3), n), per = (total * 0.85) / slots;
  const dind = parseMem(cfg.dindMemory) || Math.min(per * 0.6, 6 * 1024 ** 3);
  const runner = parseMem(cfg.runnerMemory) || Math.min(per - per * 0.6, 4 * 1024 ** 3);
  return { slots, dind, runner, overlap: n > slots && !cfg.dindMemory && !cfg.runnerMemory };
}
function renderRunners() {
  const ov = S.ov, s = ov.summary;
  if (S.scaleTo === null || S.scaleTo > s.defined) S.scaleTo = s.configured;
  const t = ov.task;
  const host = ov.host;
  const lim = memLimits(host.memTotal, S.scaleTo, ov.memory || {});
  const el = $('#tab-runners');
  const consoleOpen = el.querySelector('#task-console');
  const keepConsole = consoleOpen ? consoleOpen.textContent : '';
  el.innerHTML = `
    ${alerts(ov)}
    <div class="section-title"><h2>Scale</h2><span class="muted">one job per runner at a time</span></div>
    <div class="panel scale">
      <div>
        <div class="stepper">
          <button class="icon-btn" data-scale="-1" aria-label="Fewer runners">−</button>
          <div class="count">${S.scaleTo}</div>
          <button class="icon-btn" data-scale="1" aria-label="More runners">+</button>
          <div style="min-width:0;flex:1"><strong>${S.scaleTo === s.configured ? 'Current size' : `Change ${s.configured} → ${S.scaleTo}`}</strong>
            <div class="muted" style="font-size:12px">max ${s.defined}</div></div>
        </div>
        <p class="muted" style="font-size:13px;margin:12px 0">${lim.shared ? `Shared: one busy job may use all ${host.cpus} cores and up to ${fmtBytes(lim.runner)} runner + ${fmtBytes(lim.dind)} Docker memory; when several are busy each keeps a fair share of ${fmtBytes(lim.fair)}.` : lim.dind ? `Up to ${fmtBytes(lim.runner)} runner + ${fmtBytes(lim.dind)} Docker memory each${lim.overlap ? `, sized for ${lim.slots} full-size jobs at once` : ''}${lim.dind < 1.5 * 1024 ** 3 ? ' · <span style="color:var(--warn)">tight for heavy builds</span>' : ''}.` : ''}</p>
        <div class="btn-group">
          <button class="btn primary" id="scale-apply" ${S.scaleTo === s.configured || (t && !t.done) ? 'disabled' : ''}>Apply</button>
          <button class="btn" id="op-cleanup" ${t && !t.done ? 'disabled' : ''}>Disk cleanup</button>
          <button class="btn" id="op-update" ${t && !t.done ? 'disabled' : ''}>Rebuild & update</button>
        </div>
      </div>
      <div>
        <div class="toolbar" style="margin:0 0 8px"><strong>${t ? esc(taskTitle(t)) : 'Operations'}</strong>
          ${t ? `<span class="pill ${!t.done ? 'busy' : t.ok ? 'success' : 'failure'}">${!t.done ? 'running' : t.ok ? 'done' : 'failed'}</span>` : ''}</div>
        <div class="console" id="task-console">${t ? esc((t.lines || []).join('\n')) : ''}</div>
      </div>
    </div>
    <div class="section-title"><h2>Runners</h2><span class="muted">${s.running} running · ${s.busy} busy · ${s.stopped} stopped</span></div>
    <div class="runner-grid">${ov.pairs.map(runnerCard).join('')}</div>
    ${ov.others && ov.others.length ? `<div class="section-title"><h2>Other containers</h2></div><div class="panel">${ov.others.map((c) => ctrBlock(esc(c.service), c)).join('')}</div>` : ''}`;
  const cons = el.querySelector('#task-console');
  if (keepConsole && S.taskES && keepConsole.length > cons.textContent.length) cons.textContent = keepConsole;
  cons.scrollTop = cons.scrollHeight;
}

$('#tab-runners').addEventListener('click', async (e) => {
  const b = e.target.closest('button'); if (!b) return;
  const ov = S.ov;
  if (b.dataset.scale) {
    S.scaleTo = Math.max(1, Math.min(ov.summary.defined, S.scaleTo + Number(b.dataset.scale)));
    renderRunners(); return;
  }
  if (b.dataset.logs) { S.logService = b.dataset.logs; location.hash = 'logs'; return; }
  if (b.id === 'scale-apply') {
    const from = ov.summary.configured, to = S.scaleTo, busy = ov.pairs.filter((p) => p.n > to && p.state === 'busy');
    const ok = await confirmBox(`Scale ${from} → ${to} runners?`,
      `${to < from ? `Runners ${to + 1}–${from} will be removed.${busy.length ? ` <strong style="color:var(--bad)">${busy.map((p) => p.name).join(', ')} ${busy.length > 1 ? 'are' : 'is'} running a job that will be cancelled.</strong>` : ''}` : `${to - from} new runner(s) will be built and registered.`} Running jobs on the remaining runners continue.`,
      'Apply', to < from && busy.length > 0);
    if (ok) runTask('/api/scale', { count: to });
    return;
  }
  if (b.id === 'op-cleanup') {
    if (await confirmBox('Run disk cleanup?', 'Removes everything unused now: images, build cache, stopped containers and volumes in the runners\' Docker daemons, and old images of this stack on the host. Whatever a running job uses stays; the next builds start without cache.', 'Clean up')) runTask('/api/maintenance/cleanup');
    return;
  }
  if (b.id === 'op-update') {
    if (await confirmBox('Rebuild and update?', 'Pulls newer base images, rebuilds the runner image and restarts every runner. <strong>Running jobs are cancelled.</strong>', 'Rebuild', true)) runTask('/api/maintenance/update');
    return;
  }
  if (b.dataset.cancel) {
    const n = b.dataset.cancel, force = b.dataset.force === '1', p = ov.pairs.find((x) => String(x.n) === n);
    const job = (p && p.job && p.job.current) || 'the job';
    const ok = await confirmBox(`${force ? 'Force cancel' : 'Cancel'} the run on ${p.name}?`,
      `This cancels the <strong>whole GitHub Actions run</strong> that “${esc(job)}” belongs to, including its jobs on other runners.${force ? ' Force cancel skips <code>always()</code> steps; use it for a run that ignores a normal cancel.' : ''} It needs a token with <code>Actions: Read and write</code> (<code>CANCEL_TOKEN</code> in .env).`,
      force ? 'Force cancel' : 'Cancel run', true);
    if (!ok) return;
    b.disabled = true; b.textContent = '…';
    try { const r = await api(`/api/pairs/${n}/cancel-run`, { method: 'POST', body: { force } }); toast(`Cancel sent: ${r.repo}, run ${r.runId}`, 'ok'); }
    catch (err) { toast(err.message, 'bad', 9000); }
    refreshOverview();
    return;
  }
  const act = b.dataset.act, n = b.dataset.n;
  if (act) {
    const p = ov.pairs.find((x) => String(x.n) === n);
    const busy = p && p.state === 'busy';
    if (act !== 'start') {
      const words = { stop: ['Stop', 'stops the runner and its Docker daemon. It stops taking jobs until started again.'], restart: ['Restart', 'restarts the runner and its Docker daemon.'], 'restart-runner': ['Re-register', 'restarts only the runner process; it registers again with GitHub.'] }[act];
      const ok = await confirmBox(`${words[0]} ${p.name}?`, `This ${words[1]}${busy ? ` <strong style="color:var(--bad)">It is running “${esc(p.job && p.job.current || 'a job')}” right now, which will be cancelled.</strong>` : ''}`, words[0], act === 'stop' || busy);
      if (!ok) return;
    }
    b.disabled = true; b.textContent = '…';
    try { await api(`/api/pairs/${n}/${act}`, { method: 'POST' }); toast(`${p.name}: ${act} done`, 'ok'); }
    catch (err) { toast(err.message, 'bad', 7000); }
    refreshOverview();
  }
});

async function runTask(url, body) {
  try {
    const t = await api(url, { method: 'POST', body });
    toast(`${taskTitle(t)} started`, 'info');
    S.ov.task = t; renderRunners(); openTaskStream(t.id);
  } catch (err) { toast(err.message, 'bad', 7000); }
}
function syncTaskStream() {
  const t = S.ov && S.ov.task;
  if (t && !t.done && S.taskId !== t.id) openTaskStream(t.id);
}
function openTaskStream(id) {
  if (S.taskES) S.taskES.close();
  S.taskId = id;
  const cons = () => $('#task-console');
  let first = true;
  const es = new EventSource('/api/task/stream');
  S.taskES = es;
  es.onmessage = (ev) => {
    const c = cons(); if (!c) return;
    if (first) { c.textContent = ''; first = false; }
    const atBottom = c.scrollHeight - c.scrollTop - c.clientHeight < 40;
    c.textContent += (c.textContent ? '\n' : '') + JSON.parse(ev.data);
    if (atBottom) c.scrollTop = c.scrollHeight;
  };
  es.addEventListener('end', (ev) => {
    const d = JSON.parse(ev.data); es.close(); S.taskES = null;
    if (!d.none) toast(d.ok ? 'Operation finished' : `Operation failed: ${d.error}`, d.ok ? 'ok' : 'bad', 8000);
    refreshOverview();
  });
  es.onerror = () => { /* the browser retries automatically */ };
}

/* ---------- logs ---------- */
const LOG_MAX = 5000;
S.logLines = []; S.logPaused = false; S.logQueue = [];
const LOG_HELPERS = { 'registry-mirror': 'Docker Hub mirror', 'cache-server': 'Actions cache' };
function fillLogServices() {
  const sel = $('#log-service'); if (!S.ov) return;
  const opts = [];
  S.ov.pairs.forEach((p) => { if (p.runner) opts.push(p.name); if (p.dind) opts.push(`dind-${p.n}`); });
  (S.ov.others || []).forEach((c) => { if (c.service in LOG_HELPERS) opts.push(c.service); });
  const cur = S.logService || sel.value || opts[0];
  const note = (o) => (o.startsWith('dind') ? ' (Docker)' : LOG_HELPERS[o] ? ` (${LOG_HELPERS[o]})` : '');
  const html = opts.map((o) => `<option value="${esc(o)}" ${o === cur ? 'selected' : ''}>${esc(o)}${note(o)}</option>`).join('');
  if (sel.dataset.h !== html) { sel.innerHTML = html || '<option value="">no containers</option>'; sel.dataset.h = html; }
  if (S.logService && sel.value !== S.logService && opts.includes(S.logService)) sel.value = S.logService;
}
function classify(t) {
  if (/Running job:/.test(t)) return 'c-job';
  if (/completed with result: (Succeeded)|Listening for Jobs|Connected to GitHub|√/.test(t)) return 'c-ok';
  if (/\b(error|fail(ed|ure)?|fatal|denied|exception|panic|refused)\b/i.test(t) || /completed with result: (Failed|Canceled)/.test(t)) return 'c-err';
  if (/\bwarn(ing)?\b/i.test(t)) return 'c-warn';
  return '';
}
function logRow(l) {
  const div = document.createElement('div');
  div.className = 'l ' + (l.sys ? 'c-sys' : classify(l.m));
  const ts = l.t && validTime(l.t) ? new Date(l.t) : null;
  div.innerHTML = `<span class="ts">${ts ? `${pad(ts.getHours())}:${pad(ts.getMinutes())}:${pad(ts.getSeconds())}` : ''}</span>${highlight(l.m)}`;
  div.dataset.text = l.m.toLowerCase();
  return div;
}
function highlight(text) {
  const f = $('#log-filter').value.trim();
  if (!f) return esc(text);
  const i = text.toLowerCase().indexOf(f.toLowerCase());
  if (i < 0) return esc(text);
  return esc(text.slice(0, i)) + '<mark>' + esc(text.slice(i, i + f.length)) + '</mark>' + esc(text.slice(i + f.length));
}
function addLogLines(lines) {
  const box = $('#logbox'), f = $('#log-filter').value.trim().toLowerCase();
  const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 60;
  const frag = document.createDocumentFragment();
  for (const l of lines) {
    S.logLines.push(l);
    const row = logRow(l);
    if (f && !row.dataset.text.includes(f)) row.classList.add('hidden');
    frag.append(row);
  }
  box.append(frag);
  while (S.logLines.length > LOG_MAX) { S.logLines.shift(); box.firstChild && box.firstChild.remove(); }
  $('#log-count').textContent = `${S.logLines.length} lines`;
  if (atBottom) box.scrollTop = box.scrollHeight;
}
function logState(text, cls = '') { const el = $('#log-state'); el.textContent = text; el.className = 'dot-label ' + cls; }
function openLogs() {
  closeLogs();
  const svc = $('#log-service').value;
  if (!svc) { logState(S.ov ? 'no container' : 'loading…'); S.logNeedsOpen = true; return; }
  S.logNeedsOpen = false; S.logService = svc;
  $('#logbox').innerHTML = ''; S.logLines = []; S.logQueue = [];
  logState('connecting…');
  const es = new EventSource(`/api/logs/${encodeURIComponent(svc)}?tail=${$('#log-tail').value}`);
  S.logES = es;
  let pending = [], raf = 0;
  const flush = () => { raf = 0; if (S.logPaused) { S.logQueue.push(...pending); } else addLogLines(pending); pending = []; };
  es.addEventListener('meta', (ev) => { const d = JSON.parse(ev.data); logState(S.logPaused ? 'paused' : `live · ${d.service} (${d.state})`, S.logPaused ? 'paused' : 'on'); });
  es.onmessage = (ev) => { pending.push(JSON.parse(ev.data)); if (!raf) raf = requestAnimationFrame(flush); };
  es.addEventListener('end', (ev) => {
    const d = JSON.parse(ev.data); es.close(); S.logES = null;
    if (raf) { cancelAnimationFrame(raf); flush(); }
    addLogLines([{ m: `— ${d.message} —`, sys: true }]); logState('ended', 'err');
  });
  es.onerror = () => { if (es.readyState === EventSource.CLOSED) { logState('disconnected', 'err'); S.logES = null; } else logState('reconnecting…', 'paused'); };
}
function closeLogs() { if (S.logES) { S.logES.close(); S.logES = null; } }
$('#log-service').addEventListener('change', (e) => { S.logService = e.target.value; openLogs(); });
$('#log-tail').addEventListener('change', openLogs);
$('#log-filter').addEventListener('input', () => {
  const f = $('#log-filter').value.trim().toLowerCase();
  const box = $('#logbox'); box.innerHTML = '';
  const frag = document.createDocumentFragment();
  S.logLines.forEach((l) => { const r = logRow(l); if (f && !r.dataset.text.includes(f)) r.classList.add('hidden'); frag.append(r); });
  box.append(frag); box.scrollTop = box.scrollHeight;
});
$('#log-pause').addEventListener('click', (e) => {
  S.logPaused = !S.logPaused;
  e.target.textContent = S.logPaused ? 'Resume' : 'Pause';
  e.target.setAttribute('aria-pressed', S.logPaused);
  if (!S.logPaused) { addLogLines(S.logQueue); S.logQueue = []; logState(`live · ${S.logService}`, 'on'); } else logState(`paused (${S.logService})`, 'paused');
});
$('#log-ts').addEventListener('click', (e) => { const on = $('#logbox').classList.toggle('show-ts'); e.target.setAttribute('aria-pressed', on); });
$('#log-wrap').addEventListener('click', (e) => { const on = $('#logbox').classList.toggle('wrap'); e.target.setAttribute('aria-pressed', on); });
$('#log-clear').addEventListener('click', () => { $('#logbox').innerHTML = ''; S.logLines = []; $('#log-count').textContent = ''; });
$('#log-download').addEventListener('click', () => {
  const text = S.logLines.map((l) => `${l.t || ''} ${l.m}`).join('\n');
  const a = document.createElement('a');
  a.href = URL.createObjectURL(new Blob([text], { type: 'text/plain' }));
  a.download = `${S.logService || 'logs'}-${new Date().toISOString().slice(0, 19).replace(/:/g, '')}.log`;
  a.click(); setTimeout(() => URL.revokeObjectURL(a.href), 1000);
});

/* ---------- usage ---------- */
const PALETTE = ['#7c8cff', '#34d399', '#fbbf24', '#f472b6', '#60a5fa', '#a78bfa', '#f87171', '#2dd4bf', '#fb923c', '#a3e635', '#e879f9', '#94a3b8'];
async function loadUsage(quiet) {
  const el = $('#tab-usage');
  if (!quiet && !S.usage) el.innerHTML = '<div class="empty"><div class="spinner" style="margin:0 auto"></div></div>';
  try {
    const d = await api(`/api/usage?days=${S.usageDays}${S.usageHosted ? '&hosted=1' : ''}`);
    S.usage = d; renderUsage();
  } catch (err) { if (!quiet) el.innerHTML = `<div class="alert bad"><div class="grow">${esc(err.message)}</div></div>`; }
}
function repoColors(u) {
  const m = {}; (u.repos || []).forEach((r, i) => { m[r.repo] = PALETTE[i % PALETTE.length]; }); return m;
}
function stackedChart(el, points, colors, { labelFmt, height = 220 } = {}) {
  const W = Math.max(280, el.clientWidth || 600), H = height, padL = 40, padB = 26, padT = 10;
  const cw = W - padL - 6, ch = H - padB - padT;
  const max = Math.max(1, ...points.map((p) => p.seconds / 60));
  const step = niceStep(max / 4);
  const top = Math.ceil(max / step) * step;
  const bw = cw / points.length, gap = Math.min(6, bw * 0.25);
  const repos = Object.keys(colors);
  let svg = `<svg viewBox="0 0 ${W} ${H}" height="${H}" role="img">`;
  for (let v = 0; v <= top + 1e-9; v += step) {
    const y = padT + ch - (v / top) * ch;
    svg += `<line class="grid-line" x1="${padL}" x2="${W - 6}" y1="${y}" y2="${y}"/><text x="${padL - 6}" y="${y + 4}" text-anchor="end">${v >= 1000 ? (v / 1000).toFixed(1) + 'k' : Math.round(v)}</text>`;
  }
  const every = Math.max(1, Math.ceil(points.length / Math.floor(cw / 46)));
  points.forEach((p, i) => {
    const x = padL + i * bw + gap / 2;
    let y = padT + ch;
    const parts = repos.filter((r) => p.repos[r]).map((r) => ({ r, v: p.repos[r] / 60 }));
    Object.keys(p.repos).filter((r) => !colors[r]).forEach((r) => parts.push({ r, v: p.repos[r] / 60 }));
    parts.forEach(({ r, v }) => {
      const h = (v / top) * ch;
      y -= h;
      svg += `<rect x="${x.toFixed(1)}" y="${y.toFixed(1)}" width="${Math.max(1, bw - gap).toFixed(1)}" height="${Math.max(0.5, h).toFixed(1)}" rx="${Math.min(3, (bw - gap) / 3)}" fill="${colors[r] || '#94a3b8'}" data-i="${i}"/>`;
    });
    if (!parts.length) svg += `<rect x="${x.toFixed(1)}" y="${padT}" width="${Math.max(1, bw - gap).toFixed(1)}" height="${ch}" fill="transparent" data-i="${i}"/>`;
    if (i % every === 0) svg += `<text x="${(x + (bw - gap) / 2).toFixed(1)}" y="${H - 8}" text-anchor="middle">${esc(labelFmt(p.label))}</text>`;
  });
  svg += '</svg>';
  el.innerHTML = svg;
  el.onmousemove = el.ontouchstart = (ev) => {
    const r = ev.target.closest('rect[data-i]'); const tip = $('#chart-tip');
    if (!r) { tip.classList.add('hidden'); return; }
    const p = points[r.dataset.i];
    const rows = Object.entries(p.repos).sort((a, b) => b[1] - a[1]).map(([k, v]) => `<div><i style="display:inline-block;width:8px;height:8px;border-radius:2px;background:${colors[k] || '#94a3b8'};margin-right:6px"></i>${esc(k)}: <strong>${fmtMin(v)}</strong> min</div>`).join('');
    tip.innerHTML = `<strong>${esc(labelFmt(p.label, true))}</strong> · ${fmtMin(p.seconds)} min${rows ? `<div style="margin-top:4px">${rows}</div>` : ''}`;
    const pt = ev.touches ? ev.touches[0] : ev;
    tip.style.left = Math.min(innerWidth - 270, pt.clientX + 12) + 'px'; tip.style.top = (pt.clientY + 14) + 'px';
    tip.classList.remove('hidden');
  };
  el.onmouseleave = () => $('#chart-tip').classList.add('hidden');
}
function niceStep(x) { const p = 10 ** Math.floor(Math.log10(Math.max(x, 1e-9))); const n = x / p; return (n <= 1 ? 1 : n <= 2 ? 2 : n <= 5 ? 5 : 10) * p; }
function bucketKpi(label, b, cls = '') {
  return kpi(label, `${fmtMin(b.seconds)}<small>min</small>`, `${b.jobs} jobs${b.failed ? ` · ${b.failed} failed` : ''} · ${b.billed} billed-min`, cls);
}
const usd = (v) => `$${v.toFixed(2)}`;
const money = (m, sv) => (sv.usdToBdt ? `৳${Math.round(m.usd * sv.usdToBdt).toLocaleString()}` : usd(m.usd));
const moneySub = (m, sv) => `${m.minutes.toLocaleString()} min${sv.usdToBdt ? ` · ${usd(m.usd)}` : ''}`;
function savingsHtml(sv) {
  if (!sv) return '';
  const rows = sv.byRepo.filter((r) => r.all.minutes > 0 || !r.private);
  return `<div class="section-title"><h2>Saved vs GitHub-hosted</h2><span class="muted">≈ $${sv.rateUsd}/min list price</span></div>
    <div class="kpis">
      ${kpi('This month', money(sv.month, sv), moneySub(sv.month, sv), 'k-ok')}
      ${kpi('Last month', money(sv.lastMonth, sv), moneySub(sv.lastMonth, sv))}
      ${kpi('All time', money(sv.all, sv), moneySub(sv.all, sv), 'k-warn')}
    </div>
    <div class="panel" style="margin-top:12px"><div class="table-wrap"><table>
      <thead><tr><th>Repository</th><th class="num">This month</th><th class="num">All time</th></tr></thead>
      <tbody>${rows.map((r) => r.private
        ? `<tr><td>${esc(r.repo)}${r.known ? '' : ' <span class="muted" title="Visibility not known yet; counted as private">?</span>'}</td><td class="num">${money(r.month, sv)}<div class="sub-num">${r.month.minutes.toLocaleString()} min</div></td><td class="num"><strong>${money(r.all, sv)}</strong><div class="sub-num">${r.all.minutes.toLocaleString()} min</div></td></tr>`
        : `<tr><td>${esc(r.repo)} <span class="pill online">public</span></td><td class="muted" colspan="2">free, saves nothing</td></tr>`).join('')}
      <tr><td><strong>Total</strong></td><td class="num"><strong>${money(sv.month, sv)}</strong><div class="sub-num">${sv.month.minutes.toLocaleString()} min</div></td><td class="num"><strong>${money(sv.all, sv)}</strong><div class="sub-num">${sv.all.minutes.toLocaleString()} min</div></td></tr>
      </tbody></table></div>
      <details style="margin-top:10px"><summary class="muted" style="cursor:pointer">Per month</summary>
        <div class="table-wrap"><table><thead><tr><th>Month</th><th class="num">Minutes</th><th class="num">Saved</th></tr></thead>
        <tbody>${[...sv.byMonth].reverse().map((m) => `<tr><td>${esc(m.label)}</td><td class="num">${m.minutes.toLocaleString()}</td><td class="num">${money(m, sv)}</td></tr>`).join('')}</tbody></table></div></details>
      <div class="muted" style="font-size:12px;margin-top:8px">An estimate: every job rounded up to whole minutes × the Linux 2-core price (<code>HOSTED_RATE_USD</code>)${sv.usdToBdt ? `, at 1 USD = ${sv.usdToBdt} BDT (<code>USD_TO_BDT</code>)` : ''}. Public repositories are free on GitHub-hosted runners (${sv.publicMinutes.toLocaleString()} min here), and free minutes included in your plan are not subtracted.</div></div>`;
}
function renderUsage() {
  const { usage: u, collector: c } = S.usage;
  const colors = repoColors(u);
  const legend = Object.entries(colors).map(([k, v]) => `<span><i style="background:${v}"></i>${esc(k)}</span>`).join('');
  const maxRepo = Math.max(1, ...u.repos.map((r) => r.range.seconds));
  const dayFmt = (l, long) => { const d = new Date(l + 'T00:00:00'); return long ? d.toLocaleDateString(undefined, { weekday: 'short', month: 'short', day: 'numeric' }) : `${d.getDate()}/${d.getMonth() + 1}`; };
  const monFmt = (l, long) => { const [y, m] = l.split('-'); return new Date(+y, +m - 1, 1).toLocaleDateString(undefined, long ? { month: 'long', year: 'numeric' } : { month: 'short' }); };
  const sync = c.enabled
    ? `${c.running ? 'Syncing now…' : `Synced ${ago(c.lastRun)}`} · every ${esc(c.every)}${c.lastError ? ` · <span style="color:var(--bad)">${esc(c.lastError)}</span>` : ''}`
    : `<span style="color:var(--warn)">${esc(c.reason)}</span>`;
  $('#tab-usage').innerHTML = `
    <div class="toolbar">
      <div class="seg" id="range-seg">${[7, 30, 90, 365].map((d) => `<button data-days="${d}" class="${S.usageDays === d ? 'active' : ''}">${d === 365 ? '1 year' : d + ' days'}</button>`).join('')}</div>
      <div class="btn-group" style="align-items:center">
        <label class="switch"><input type="checkbox" id="hosted-toggle" ${S.usageHosted ? 'checked' : ''}> GitHub-hosted too</label>
        <button class="btn sm" id="sync-now" ${!c.enabled || c.running ? 'disabled' : ''}>Sync now</button>
        <a class="btn sm" href="/api/usage.csv?days=${S.usageDays}${S.usageHosted ? '&hosted=1' : ''}">CSV</a>
      </div>
    </div>
    <div class="muted" style="font-size:12px;margin:-4px 2px 12px">${sync} · times in ${esc(u.tz)}</div>
    <div class="kpis">
      ${bucketKpi('Today', u.today, 'k-busy')}
      ${bucketKpi('Yesterday', u.yesterday)}
      ${bucketKpi('This month', u.month, 'k-ok')}
      ${bucketKpi('Last month', u.lastMonth)}
      ${bucketKpi(`Last ${u.days} days`, u.range)}
      ${bucketKpi('All time', u.all, 'k-warn')}
    </div>
    ${!u.all.jobs ? `<div class="panel" style="margin-top:12px"><div class="empty"><strong>No jobs recorded yet</strong>${c.enabled ? 'The first sync can take a minute.' : 'Give the dashboard a token with <code>Actions: Read-only</code> (<code>USAGE_TOKEN</code> in .env, or add that permission to <code>ORG_PAT</code>) and restart it.'}</div></div>` : `
    ${savingsHtml(S.usage.savings)}
    <div class="section-title"><h2>Minutes per day</h2><span class="muted">${fmtMin(u.range.seconds)} min in ${u.days} days</span></div>
    <div class="panel"><div class="chart" id="chart-daily"></div><div class="legend">${legend}</div></div>
    <div class="section-title"><h2>Per repository</h2></div>
    <div class="panel"><div class="table-wrap"><table>
      <thead><tr><th>Repository</th><th class="num">Today</th><th class="num">This month</th><th class="num">${u.days} days</th><th class="num">All time</th><th class="num">Jobs</th><th class="num">Avg job</th></tr></thead>
      <tbody>${u.repos.map((r) => `<tr><td><span class="swatch" style="background:${colors[r.repo]}"></span>${esc(r.repo)}</td>
        <td class="num">${fmtMin(r.today.seconds)}</td><td class="num">${fmtMin(r.month.seconds)}</td>
        <td class="num">${fmtMin(r.range.seconds)}<span class="share"><span style="width:${pct(r.range.seconds, maxRepo)}%"></span></span></td>
        <td class="num"><strong>${fmtMin(r.all.seconds)}</strong></td><td class="num">${r.all.jobs}</td><td class="num">${fmtHM(r.avgSeconds)}</td></tr>`).join('')}
      <tr><td><strong>Total</strong></td><td class="num"><strong>${fmtMin(u.today.seconds)}</strong></td><td class="num"><strong>${fmtMin(u.month.seconds)}</strong></td><td class="num"><strong>${fmtMin(u.range.seconds)}</strong></td><td class="num"><strong>${fmtMin(u.all.seconds)}</strong></td><td class="num"><strong>${u.all.jobs}</strong></td><td></td></tr>
      </tbody></table></div><div class="muted" style="font-size:12px;margin-top:8px">Minutes of job time. Runners work in parallel, so totals can be larger than the elapsed time.</div></div>
    <div class="section-title"><h2>Minutes per month</h2></div>
    <div class="panel"><div class="chart" id="chart-monthly"></div></div>
    <div class="grid" style="grid-template-columns:repeat(auto-fit,minmax(min(100%,420px),1fr));margin-top:12px">
      <div><div class="section-title"><h2>Slowest jobs · ${u.days} days</h2></div>
        <div class="panel"><div class="table-wrap"><table><thead><tr><th>Job</th><th class="num">Runs</th><th class="num">Total</th><th class="num">Avg</th><th class="num">Max</th></tr></thead>
        <tbody>${u.topJobs.map((j) => `<tr><td class="wrap">${esc(j.key)}${j.failed ? ` <span class="pill failure">${j.failed} failed</span>` : ''}</td><td class="num">${j.jobs}</td><td class="num">${fmtMin(j.seconds)}m</td><td class="num">${fmtHM(j.avgSeconds)}</td><td class="num">${fmtHM(j.maxSeconds)}</td></tr>`).join('') || '<tr><td colspan="5" class="muted">No jobs in this range</td></tr>'}</tbody></table></div></div></div>
      <div><div class="section-title"><h2>Per runner · ${u.days} days</h2></div>
        <div class="panel"><div class="table-wrap"><table><thead><tr><th>Runner</th><th class="num">Jobs</th><th class="num">Minutes</th><th class="num">Avg</th></tr></thead>
        <tbody>${u.runners.map((r) => `<tr><td>${esc(r.key)}</td><td class="num">${r.jobs}</td><td class="num">${fmtMin(r.seconds)}</td><td class="num">${fmtHM(r.avgSeconds)}</td></tr>`).join('') || '<tr><td colspan="4" class="muted">No jobs in this range</td></tr>'}</tbody></table></div></div></div>
    </div>
    <div class="section-title"><h2>Recent jobs</h2><span class="muted">${u.recent.length} latest</span></div>
    <div class="jobs">${u.recent.slice(0, S.showAllJobs ? 60 : 15).map((j) => `<div class="jobcard">
        <div class="t">${esc(j.job)}</div><div class="d">${fmtHM(j.seconds)}</div>
        <div class="m">${esc(j.repo)} · ${esc(j.workflow)} · ${esc(j.runner || '?')}${j.selfHosted ? '' : ' · hosted'}</div>
        <div class="m right">${fmtTime(j.started)} <span class="pill ${j.conclusion === 'success' ? 'success' : j.conclusion === 'cancelled' ? 'cancelled' : 'failure'}">${esc(j.conclusion)}</span>${j.url ? ` <a href="${esc(j.url)}" target="_blank" rel="noopener noreferrer">↗</a>` : ''}</div>
      </div>`).join('')}</div>
    ${u.recent.length > 15 && !S.showAllJobs ? '<div style="text-align:center;margin-top:10px"><button class="btn sm" id="more-jobs">Show all ' + u.recent.length + '</button></div>' : ''}`}
    <div id="chart-tip" class="tip hidden"></div>`;
  if (u.all.jobs) {
    stackedChart($('#chart-daily'), u.daily, colors, { labelFmt: dayFmt });
    stackedChart($('#chart-monthly'), u.monthly, colors, { labelFmt: monFmt, height: 180 });
  }
}
$('#tab-usage').addEventListener('click', async (e) => {
  const d = e.target.closest('[data-days]');
  if (d) { S.usageDays = Number(d.dataset.days); store.set('usageDays', S.usageDays); loadUsage(); return; }
  if (e.target.id === 'more-jobs') { S.showAllJobs = true; renderUsage(); return; }
  if (e.target.id === 'sync-now') {
    try { await api('/api/usage/sync', { method: 'POST' }); toast('Sync started', 'ok'); setTimeout(() => loadUsage(true), 4000); }
    catch (err) { toast(err.message, 'bad'); }
  }
});
$('#tab-usage').addEventListener('change', (e) => {
  if (e.target.id === 'hosted-toggle') { S.usageHosted = e.target.checked; store.set('usageHosted', S.usageHosted); loadUsage(); }
});
let resizeT; addEventListener('resize', () => { clearTimeout(resizeT); resizeT = setTimeout(() => { if (S.tab === 'usage' && S.usage) renderUsage(); }, 200); });

/* ---------- activity ---------- */
async function loadAudit() {
  const el = $('#tab-activity');
  try {
    const [list, al] = await Promise.all([api('/api/audit'), api('/api/alerts').catch(() => null)]);
    const ICON = { alert: '🔴', resolved: '✅', event: '⚠️', test: '🔔' };
    const alertsHtml = al && (al.history || []).length ? `<div class="section-title"><h2>Alerts</h2><span class="muted">${(al.channels || []).length ? 'sent to ' + esc(al.channels.join(', ')) : 'dashboard only'}</span></div>
      <div class="panel"><div class="timeline">${al.history.slice(0, 40).map((a) => `<div class="ev"><span>${ICON[a.kind] || '•'}</span>
        <div class="what"><strong>${esc(a.title)}</strong>${a.text ? `<div class="muted">${esc(a.text)}</div>` : ''}${a.error ? `<div style="color:var(--bad)">not delivered: ${esc(a.error)}</div>` : ''}</div>
        <span class="muted nowrap" title="${new Date(a.at * 1000).toLocaleString()}">${ago(a.at * 1000)}</span></div>`).join('')}</div></div>` : '';
    const kind = (e) => /failed/.test(e.action) || (e.result && e.result !== 'ok' && e.result !== 'started') ? 'bad' : /login/.test(e.action) ? '' : e.result === 'started' ? 'warn' : 'ok';
    el.innerHTML = `${alertsHtml}<div class="section-title"><h2>Activity</h2><button class="btn sm" id="audit-refresh">Refresh</button></div>
      <div class="panel"><div class="timeline">${list.map((e) => `<div class="ev"><i class="${kind(e)}"></i>
        <div class="what"><strong>${esc(e.user || '?')}</strong> · ${esc(e.action)} ${e.target ? `<span class="muted">${esc(e.target)}</span>` : ''}${e.result && e.result !== 'ok' && e.result !== 'started' ? `<div class="muted" style="color:var(--bad)">${esc(e.result)}</div>` : ''}</div>
        <span class="muted nowrap" title="${new Date(e.at * 1000).toLocaleString()}">${ago(e.at * 1000)}</span></div>`).join('') || '<div class="empty">Nothing yet.</div>'}</div></div>`;
  } catch (err) { el.innerHTML = `<div class="alert bad"><div class="grow">${esc(err.message)}</div></div>`; }
}
$('#tab-activity').addEventListener('click', (e) => { if (e.target.id === 'audit-refresh') loadAudit(); });

/* ---------- settings ---------- */
function alertsPanel(al) {
  if (!al) return '';
  const channels = al.channels || [], st = al.settings, has = channels.length > 0;
  const chip = (name) => `<span class="pill ${channels.includes(name) ? 'online' : 'absent'}">${name}${channels.includes(name) ? '' : ' · not set'}</span>`;
  return `<div class="section-title"><h2>Alerts</h2></div>
    <div class="panel">
      <div class="btn-group" style="margin-bottom:10px">${chip('telegram')} ${chip('discord')} ${chip('webhook')}</div>
      ${has ? '' : '<p class="muted" style="margin-top:0">No channel is set up, so problems only show in the dashboard. Add <code>TELEGRAM_BOT_TOKEN</code> and <code>TELEGRAM_CHAT_ID</code> (or <code>DISCORD_WEBHOOK_URL</code>, <code>ALERT_WEBHOOK_URL</code>) to .env and run <code>./run.sh dashboard</code> again.</p>'}
      <dl class="kv">
        <dt>Runner down</dt><dd>not running, or not connected to GitHub, for ${st.offlineMinutes} min</dd>
        <dt>Stuck job</dt><dd>${st.stuckHours > 0 ? `busy for more than ${st.stuckHours} h` : 'off'}</dd>
        <dt>Disk</dt><dd>${st.diskPercent > 0 ? `Docker disk at ${st.diskPercent}% or more` : 'off'}</dd>
        <dt>Memory</dt><dd>${st.memPercent > 0 ? `server RAM at ${st.memPercent}% or more for ${st.memMinutes} min` : 'off'}</dd>
        <dt>Failing job</dt><dd>${st.failStreak} failed runs in a row, the last within ${st.failWindowHours} h</dd>
        <dt>Out of memory</dt><dd>a container's memory limit killed a process</dd>
        <dt>Reminder</dt><dd>${st.repeatHours > 0 ? `every ${st.repeatHours} h while a problem lasts` : 'off'}${st.resolved ? ' · tells you when it is over' : ''}</dd>
      </dl>
      <div class="btn-group"><button class="btn" id="alert-test" ${has ? '' : 'disabled'}>Send test alert</button></div>
    </div>`;
}
function backupsPanel(bk) {
  if (!bk) return '';
  const l = bk.last && bk.last.at ? bk.last : null;
  return `<div class="section-title"><h2>Backups</h2></div>
    <div class="panel">
      <dl class="kv">
        <dt>Schedule</dt><dd>${bk.enabled ? `daily at ${esc(bk.at)} · keeps the last ${bk.keep}` : 'off (BACKUP_AT=off)'}</dd>
        <dt>Telegram</dt><dd>${bk.telegram ? 'a copy is sent after every backup (job history and activity; no passwords)' : '<span class="muted">not set up (TELEGRAM_BOT_TOKEN, TELEGRAM_CHAT_ID)</span>'}</dd>
        <dt>Last backup</dt><dd>${l ? `${ago(l.at * 1000)} · <span class="mono">${esc(l.name)}</span>${l.telegram === 'sent' ? ' · sent to Telegram' : l.telegram === 'not configured' ? '' : ` · <span style="color:var(--bad)">Telegram: ${esc(l.telegram)}</span>`}` : 'none yet'}</dd>
      </dl>
      ${(bk.list || []).length ? `<div class="table-wrap"><table><thead><tr><th>File (in the dashboard's data volume)</th><th class="num">Size</th><th class="num">Taken</th></tr></thead>
        <tbody>${(bk.list || []).map((f) => `<tr><td class="mono">${esc(f.name)}</td><td class="num">${fmtBytes(f.size)}</td><td class="num">${ago(f.at * 1000)}</td></tr>`).join('')}</tbody></table></div>` : ''}
      <div class="btn-group" style="margin-top:10px"><button class="btn" id="backup-now">Back up now</button></div>
    </div>`;
}
function qrSvg(rows) {
  const n = rows.length, q = 4, size = n + 2 * q;
  let d = '';
  rows.forEach((row, y) => { for (let x = 0; x < n; x++) if (row[x] === '1') d += `M${x + q} ${y + q}h1v1h-1z`; });
  return `<svg class="qr" viewBox="0 0 ${size} ${size}" role="img" aria-label="QR code for your authenticator app" shape-rendering="crispEdges"><rect width="${size}" height="${size}" fill="#fff"/><path d="${d}" fill="#000"/></svg>`;
}
/* The two-factor panel is a small state machine: idle, password, setup, codes, off, regen. */
S.tf = { stage: 'idle' };
function twofaPanel() {
  const t = S.me.twofa || {}, st = S.tf, err = st.error ? `<div class="form-error" id="tf-error">${esc(st.error)}</div>` : '<div class="form-error" id="tf-error"></div>';
  let body;
  if (st.stage === 'password') {
    body = `<form class="form" id="tf-form" data-tf="setup"><p class="muted" style="margin:0">Enter your password to start.</p>
      <label>Password<input type="password" name="password" autocomplete="current-password" required></label>${err}
      <div class="btn-group"><button class="btn primary" type="submit">Continue</button><button class="btn" type="button" data-tf="cancel">Cancel</button></div></form>`;
  } else if (st.stage === 'setup') {
    body = `<form class="form" id="tf-form" data-tf="enable" style="max-width:none"><div class="setup-grid">
        <div>${qrSvg(st.data.qr)}</div>
        <div class="form">
          <p style="margin:0">1. Scan the QR code with an authenticator app (Google Authenticator, Microsoft Authenticator, Authy, 1Password ...). On a phone, <a href="${esc(st.data.uri)}">tap here to open the app</a> instead.</p>
          <div><span class="muted" style="font-size:12px">Or type this key into the app:</span><div class="secret" id="tf-secret">${esc(st.data.secret)}</div></div>
          <p style="margin:0">2. Enter the 6-digit code the app shows.</p>
          <label>Code<input name="code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9 ]*" maxlength="7" placeholder="123456" required></label>${err}
          <div class="btn-group"><button class="btn primary" type="submit">Turn on</button><button class="btn" type="button" data-tf="cancel">Cancel</button></div>
        </div></div></form>`;
  } else if (st.stage === 'codes') {
    body = `<p style="margin:0 0 4px"><strong>Save your recovery codes.</strong> Each works once if you lose your phone. They are shown only now.</p>
      <div class="codes" id="tf-codes">${st.codes.map((c) => `<code>${esc(c)}</code>`).join('')}</div>
      <div class="btn-group"><button class="btn" type="button" data-tf="copy">Copy</button><button class="btn primary" type="button" data-tf="done">I have saved them</button></div>`;
  } else if (st.stage === 'off' || st.stage === 'regen') {
    body = `<form class="form" id="tf-form" data-tf="${st.stage === 'off' ? 'disable' : 'recovery'}"><p class="muted" style="margin:0">${st.stage === 'off' ? 'Turn off two-factor sign-in.' : 'Make 10 new recovery codes; the old ones stop working.'} Enter your password and a current code.</p>
      <label>Password<input type="password" name="password" autocomplete="current-password" required></label>
      <label>Code (or a recovery code)<input name="code" autocomplete="one-time-code" autocapitalize="none" spellcheck="false" maxlength="14" required></label>${err}
      <div class="btn-group"><button class="btn ${st.stage === 'off' ? 'danger' : 'primary'}" type="submit">${st.stage === 'off' ? 'Turn off' : 'Make new codes'}</button><button class="btn" type="button" data-tf="cancel">Cancel</button></div></form>`;
  } else if (t.enabled) {
    body = `<p style="margin:0 0 10px"><span class="pill online">On</span> You are asked for a code after your password. ${t.recoveryLeft} recovery code${t.recoveryLeft === 1 ? '' : 's'} left.</p>
      <div class="btn-group"><button class="btn" data-tf="regen">New recovery codes</button>${t.required ? '' : '<button class="btn danger" data-tf="off">Turn off</button>'}</div>`;
  } else {
    body = `${t.required ? '<div class="alert warn"><div class="grow"><strong>Required.</strong> The administrator requires two-factor sign-in. Set it up to use the dashboard.</div></div>' : ''}
      <p style="margin:0 0 10px"><span class="pill absent">Off</span> Add a code from your phone to your password, so that a stolen password is not enough.</p>
      <div class="btn-group"><button class="btn primary" data-tf="password">Set up two-factor sign-in</button></div>`;
  }
  return `<div class="panel" id="twofa-panel">${body}</div>`;
}
function renderTwofa() { const el = $('#twofa-panel'); if (el) el.outerHTML = twofaPanel(); }
async function renderSettings() {
  try { S.me = await api('/api/me'); } catch { return; }
  const [al, bk] = await Promise.all([api('/api/alerts').catch(() => null), api('/api/backups').catch(() => null)]);
  const m = S.me, ov = S.ov || {}, c = m.usage;
  const locked = needsSetup();
  const twofaBlock = `<div class="section-title"><h2>Two-factor sign-in</h2></div>${twofaPanel()}`;
  $('#tab-settings').innerHTML = (locked ? twofaBlock : alertsPanel(al) + backupsPanel(bk)) + `
    <div class="section-title"><h2>Account</h2></div>
    <div class="panel"><p style="margin-top:0">Signed in as <strong>${esc(m.user.name)}</strong></p>
      <form class="form" id="pw-form">
        <label>Current password<input type="password" name="current" autocomplete="current-password" required></label>
        <label>New password<input type="password" name="new" autocomplete="new-password" minlength="8" required></label>
        <label>Repeat new password<input type="password" name="again" autocomplete="new-password" minlength="8" required></label>
        <div class="form-error" id="pw-error"></div>
        <div class="btn-group"><button class="btn primary" type="submit">Change password</button><button class="btn danger" type="button" id="logout-2">Sign out</button></div>
      </form></div>
    ${locked ? '' : twofaBlock}
    <div class="section-title"><h2>System</h2></div>
    <div class="panel"><dl class="kv">
      <dt>Cloudflare Access</dt><dd>${m.access && m.access.enabled ? `enforced${m.access.email ? ' · signed in there as ' + esc(m.access.email) : ''}` : '<span class="muted">not set (CF_ACCESS_TEAM_DOMAIN, CF_ACCESS_AUD)</span>'}</dd>
      <dt>Organization</dt><dd>${esc(m.org || '—')}</dd>
      <dt>Compose project</dt><dd class="mono">${esc(m.project)}</dd>
      <dt>Time zone</dt><dd>${esc(m.tz)}</dd>
      <dt>Usage sync</dt><dd>${c.enabled ? `every ${esc(c.every)} · last ${ago(c.lastRun)}${c.lastError ? ` · <span style="color:var(--bad)">${esc(c.lastError)}</span>` : ''}` : `<span style="color:var(--warn)">${esc(c.reason)}</span>`}</dd>
      <dt>GitHub</dt><dd>${ov.githubError ? `<span style="color:var(--warn)">${esc(ov.githubError)}</span>` : 'connected'}</dd>
      <dt>Docker</dt><dd>${ov.dockerError ? `<span style="color:var(--bad)">${esc(ov.dockerError)}</span>` : 'connected'}</dd>
      <dt>Version</dt><dd class="mono">${esc(m.version)}</dd>
    </dl></div>`;
}
$('#tab-settings').addEventListener('submit', async (e) => {
  if (e.target.id !== 'pw-form') return;
  e.preventDefault();
  const f = e.target; $('#pw-error').textContent = '';
  if (f.new.value !== f.again.value) { $('#pw-error').textContent = 'The new passwords do not match'; return; }
  try { await api('/api/password', { method: 'POST', body: { current: f.current.value, new: f.new.value } }); f.reset(); toast('Password changed. Other sessions were signed out.', 'ok'); }
  catch (err) { $('#pw-error').textContent = err.message; }
});
async function tfAction(kind, f) {
  const v = (n) => (f && f[n] ? f[n].value : '');
  try {
    if (kind === 'setup') { S.tf = { stage: 'setup', data: await api('/api/2fa/setup', { method: 'POST', body: { password: v('password') } }) }; }
    else if (kind === 'enable') { const wasBlocked = needsSetup(); const r = await api('/api/2fa/enable', { method: 'POST', body: { code: v('code') } }); S.tf = { stage: 'codes', codes: r.recovery, unlock: wasBlocked }; S.me = await api('/api/me'); }
    else if (kind === 'disable') { await api('/api/2fa/disable', { method: 'POST', body: { password: v('password'), code: v('code') } }); S.tf = { stage: 'idle' }; S.me = await api('/api/me'); toast('Two-factor sign-in is off.', 'info'); }
    else if (kind === 'recovery') { const r = await api('/api/2fa/recovery', { method: 'POST', body: { password: v('password'), code: v('code') } }); S.tf = { stage: 'codes', codes: r.recovery }; S.me = await api('/api/me'); }
  } catch (err) { S.tf.error = err.message; }
  renderTwofa();
}
$('#tab-settings').addEventListener('submit', (e) => {
  const f = e.target;
  if (f.id === 'tf-form') { e.preventDefault(); const kind = f.dataset.tf; const btn = f.querySelector('button[type=submit]'); if (btn) btn.disabled = true; tfAction(kind, f); }
});
$('#tab-settings').addEventListener('click', async (e) => {
  const tf = e.target.closest('[data-tf]');
  if (tf && tf.tagName === 'BUTTON') {
    const k = tf.dataset.tf;
    if (k === 'cancel') { S.tf = { stage: 'idle' }; renderTwofa(); }
    else if (k === 'password' || k === 'off' || k === 'regen') { S.tf = { stage: k }; renderTwofa(); const first = $('#twofa-panel input'); if (first) first.focus(); }
    else if (k === 'copy') { try { await navigator.clipboard.writeText(S.tf.codes.join('\n')); toast('Copied', 'ok'); } catch { toast('Select the codes and copy them by hand', 'warn'); } }
    else if (k === 'done') { const unlock = S.tf.unlock; S.tf = { stage: 'idle' }; if (unlock) showApp(); else renderTwofa(); }  // required mode: the other tabs unlock now
    return;
  }
  const id = e.target.id;
  if (id === 'logout-2') $('#logout-btn').click();
  if (id === 'alert-test' || id === 'backup-now') {
    const b = e.target, label = b.textContent; b.disabled = true; b.textContent = '…';
    try {
      if (id === 'alert-test') { const r = await api('/api/alerts/test', { method: 'POST' }); toast(`Test alert sent to ${Object.keys(r.results).join(', ')}`, 'ok'); }
      else { const r = await api('/api/backups', { method: 'POST' }); toast(`Backup ${r.name} (${fmtBytes(r.size)})${r.telegram === 'sent' ? ', sent to Telegram' : r.telegram === 'not configured' ? '' : ': Telegram failed, ' + r.telegram}`, r.telegram && r.telegram !== 'sent' && r.telegram !== 'not configured' ? 'warn' : 'ok', 7000); }
    } catch (err) { toast(err.message, 'bad', 9000); }
    b.textContent = label; renderSettings();
  }
});

/* ---------- start ---------- */
(async () => {
  try { S.me = await api('/api/me'); showApp(); }
  catch { showLogin(); }
})();
