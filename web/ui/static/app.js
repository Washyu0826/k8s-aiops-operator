// Keeps the server-rendered page current. Every part marked data-live is
// replaced when the server renders it differently, except while somebody is
// typing in it. All text comes from the server already escaped.
const every = 3000;
const rendered = new Map(); // id -> last HTML from the server
const byId = (id) => document.getElementById(id);
const live = byId('live');
let lastUpdate = Date.now();

const two = (n) => String(n).padStart(2, '0');
function span(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s} s`;
  if (s < 3600) return `${Math.floor(s / 60)} min`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ${Math.floor((s % 3600) / 60)} min`;
  return `${Math.floor(s / 86400)} d`;
}

function tick() {
  const now = Date.now();
  for (const el of document.querySelectorAll('time[data-f]')) {
    const at = new Date(el.dateTime);
    if (!el.title) el.title = el.textContent;
    const day = `${at.getFullYear()}-${two(at.getMonth() + 1)}-${two(at.getDate())}`;
    const clock = `${two(at.getHours())}:${two(at.getMinutes())}:${two(at.getSeconds())}`;
    const text = el.dataset.f === 'ago' ? `${span(now - at)} ago`
      : at.toDateString() === new Date().toDateString() ? clock : `${day} ${clock}`;
    if (el.textContent !== text) el.textContent = text;
  }
  for (const bar of document.querySelectorAll('progress[data-to]')) {
    const from = Date.parse(bar.dataset.from), to = Date.parse(bar.dataset.to);
    bar.max = to - from;
    bar.value = Math.min(now - from, to - from);
    const left = bar.parentElement.querySelector('[data-left]');
    if (left) left.textContent = now < to ? `At most ${span(to - now)} left` : 'Waiting for the result';
  }
  if (live) {
    const lost = now - lastUpdate > 4 * every && !document.hidden;
    live.classList.toggle('lost', lost);
    const text = lost ? `Not updating for ${span(now - lastUpdate)}. Is the port-forward still running?` : 'Updates by itself';
    if (live.textContent !== text) live.textContent = text;
  }
}

function prepare(root) {
  for (const el of root.querySelectorAll('[data-zone]')) el.textContent = Intl.DateTimeFormat().resolvedOptions().timeZone;
  for (const input of root.querySelectorAll('#approvedBy')) {
    if (!input.value) input.value = localStorage.getItem('approvedBy') || '';
  }
  for (const input of root.querySelectorAll('#image[data-current]')) checkImage(input);
}

function checkImage(input) {
  const same = input.dataset.current && input.value.trim() === input.dataset.current;
  input.setCustomValidity(same ? 'This is the image that is failing now. Correct it first.' : '');
}

async function refresh() {
  let next;
  try {
    const response = await fetch(location.href, { headers: { Accept: 'text/html' } });
    if (!response.ok) return;
    next = new DOMParser().parseFromString(await response.text(), 'text/html');
  } catch { return; }
  lastUpdate = Date.now();
  const old = [...document.querySelectorAll('[data-live]')];
  const same = old.map((el) => el.id).join() === [...next.querySelectorAll('[data-live]')].map((el) => el.id).join();
  if (!same) return location.reload(); // the first incident appeared, or the last one went
  if (document.title !== next.title) document.title = next.title;
  for (const el of old) {
    const fresh = next.getElementById(el.id);
    if (fresh.outerHTML === rendered.get(el.id)) continue;
    // Keep what is being typed, unless the form is gone because somebody
    // else has decided in the meantime.
    if (el.querySelector('form.edited') && fresh.querySelector('form')) continue;
    rendered.set(el.id, fresh.outerHTML);
    const focus = el.contains(document.activeElement) && document.activeElement.id;
    for (const d of el.querySelectorAll('details[open][id]')) fresh.querySelector(`#${d.id}`)?.setAttribute('open', '');
    if (el.dataset.state && el.dataset.state !== fresh.dataset.state) announce(`${fresh.dataset.name}: ${fresh.dataset.state}`);
    prepare(fresh);
    el.replaceWith(fresh);
    if (focus) byId(focus)?.focus({ preventScroll: true });
  }
  tick();
}

const speaker = document.createElement('p');
speaker.className = 'sr';
speaker.setAttribute('role', 'status');
document.body.append(speaker);
const announce = (text) => { speaker.textContent = text; };

async function showOutput(link) {
  const url = new URL(link.href), panel = byId('output');
  let fresh;
  panel.setAttribute('aria-busy', 'true');
  try {
    const response = await fetch(url);
    if (!response.ok) throw new Error(await response.text());
    fresh = new DOMParser().parseFromString(await response.text(), 'text/html').getElementById('output');
  } catch (err) {
    fresh = panel.cloneNode(true);
    fresh.querySelector('.error')?.remove();
    const p = document.createElement('p');
    p.className = 'error';
    p.textContent = `The output could not be read: ${err.message}`;
    fresh.append(p);
  }
  fresh.removeAttribute('aria-busy');
  panel.replaceWith(fresh);
  tick();
  const quote = url.hash && fresh.querySelector(url.hash);
  if (quote) quote.classList.add('shown');
  if (quote) quote.closest('pre').scrollTop = quote.offsetTop - quote.closest('pre').offsetTop - 60;
  const calm = matchMedia('(prefers-reduced-motion: reduce)').matches;
  (quote ? quote.closest('pre') : fresh).scrollIntoView({ block: 'nearest', behavior: calm ? 'auto' : 'smooth' });
}

document.addEventListener('click', (event) => {
  if (event.ctrlKey || event.metaKey || event.shiftKey) return;
  const el = event.target.closest('[data-fill],[data-output],[data-print]');
  if (!el) return;
  if (el.dataset.fill) {
    const input = byId(el.dataset.fill);
    input.value = el.dataset.value;
    input.form.classList.add('edited');
  } else if ('output' in el.dataset) {
    event.preventDefault();
    showOutput(el);
  } else if (el.tagName === 'BUTTON') {
    print();
  }
});

document.addEventListener('input', (event) => {
  event.target.form?.classList.add('edited');
  if (event.target.id === 'image') checkImage(event.target);
});

document.addEventListener('submit', async (event) => {
  const form = event.target;
  if (form.method !== 'post') return;
  event.preventDefault();
  const button = form.querySelector('[type=submit]'), error = form.querySelector('.error');
  const name = form.querySelector('#approvedBy');
  if (name) localStorage.setItem('approvedBy', name.value.trim());
  button.disabled = true;
  error.textContent = '';
  try {
    const response = await fetch(form.action, { method: 'POST', body: new URLSearchParams(new FormData(form)) });
    if (!response.ok) throw new Error(await response.text());
    for (const f of document.querySelectorAll('form.edited')) f.classList.remove('edited');
    await refresh();
  } catch (err) {
    error.textContent = err.message.trim() || 'The server did not answer.';
  } finally {
    button.disabled = false;
  }
});

for (const el of document.querySelectorAll('[data-live]')) rendered.set(el.id, el.outerHTML);
prepare(document);
tick();
setInterval(tick, 1000);
if (rendered.size) {
  setInterval(() => { if (!document.hidden) refresh(); }, every);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) { lastUpdate = Date.now(); refresh(); } });
}
