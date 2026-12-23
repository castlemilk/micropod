import { stage } from './pods.js';
import { RIVALS, BEHIND, TERM, CODE, POSTS } from './data.js';
import { TOOLS } from './tools.js';
import { app, tray, wire } from './app.js';
const $ = (s, r = document) => r.querySelector(s), $$ = (s, r = document) => [...r.querySelectorAll(s)], esc = s => String(s).replace(/[&<>"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
const calm = matchMedia('(prefers-reduced-motion: reduce)'), fine = matchMedia('(hover: hover) and (pointer: fine)'), root = document.documentElement; root.classList.add('js');
const seen = (el, f, margin = '-18% 0px') => { const o = new IntersectionObserver(es => es.forEach(e => { if (e.isIntersecting) { o.disconnect(); f(); } }), { rootMargin: margin }); o.observe(el); };

/* menu */
const mega = $('#mega'), openers = $$('[aria-controls=mega]'), menu = on => { mega.hidden = !on; openers.forEach(b => b.setAttribute('aria-expanded', on)); };
openers.forEach(b => b.onclick = () => menu(mega.hidden)); mega.addEventListener('click', e => e.target.closest('a') && menu(false));
document.addEventListener('keydown', e => { if (e.key === 'Escape' && !mega.hidden) { menu(false); openers.find(b => b.offsetParent)?.focus(); } }); document.addEventListener('pointerdown', e => { if (!mega.hidden && !e.target.closest('header')) menu(false); });

/* scroll: one number for the opening, one for the engine */
const hero = $('.hero'), pin = $('.pin'), eng = $('.engine'), layers = $$('#layers li'); let s = 0, tick = 0, picked = -1;
const part = el => { const r = el.getBoundingClientRect(); return Math.min(1, Math.max(0, -r.top / Math.max(1, r.height - innerHeight))); };
const scroll = () => { tick = 0; s = calm.matches ? 0 : part(hero); pin.style.setProperty('--s', s.toFixed(3)); const n = Math.min(4, Math.floor(part(eng) * 5)); if (n !== picked) { picked = n; layers.forEach((l, i) => l.classList.toggle('on', i === n)); } };
addEventListener('scroll', () => { tick ||= requestAnimationFrame(scroll); }, { passive: true }); addEventListener('resize', scroll); scroll();

/* the two live scenes */
// They follow the device's reduce motion setting until someone presses play or pause, which then holds for both.
const heard = []; let choice = null; const still = { get matches() { return choice === null ? calm.matches : choice === 'still'; }, addEventListener: (_, f) => heard.push(f) };
const draft = 'draft' in root.dataset, label = () => $$('.motion').forEach(m => { const off = m.dataset.off = still.matches, flat = $('.scene', m.parentElement).dataset.drawn === 'flat'; $('span', m).textContent = off ? 'Play motion' : 'Pause motion'; $('path', m).setAttribute('d', off ? 'M7 4l14 8-14 8z' : 'M6 4h4v16H6zM14 4h4v16h-4z'); $('p', m).textContent = off && choice === null ? 'Still, because this device asks for less motion' : flat ? 'Drawn simply, because 3D is off in this browser' + (draft ? ': ' + $('.scene', m.parentElement).dataset.why : '') : ''; });
const field = stage($('#field'), 'field', { calm: still, fine, progress: () => s, tell: label }); const yard = stage($('#yard'), 'yard', { calm: still, fine, tell: label });
if (draft) { let was = [0, 0]; setInterval(() => { if (document.hidden) return; [field, yard].forEach((v, i) => { const m = $$('.motion')[i]; if (v.seen && !still.matches && v.frames === was[i]) $('p', m).textContent = 'No new picture in 3 seconds'; was[i] = v.frames; }); }, 3000); }
setInterval(() => { if (field.seen && !still.matches && !document.hidden) field.kick(Math.random() * 9 - 2, Math.random() * 7 - 4); }, 5200);
const turn = () => { heard.forEach(f => f()); label(); }; calm.addEventListener?.('change', turn); label();
$$('.motion button').forEach(b => { b.onclick = e => { e.stopPropagation(); choice = still.matches ? 'moving' : 'still'; turn(); }; });
pin.addEventListener('click', e => { if (e.target.closest('a')) return; const p = e.target.closest('.tap') ? null : field.point?.(e); field.kick(...(p || [0, 0])); });

/* each demo plays by itself while it is on screen, and is the visitor's from the first press or key */
const wait = ms => new Promise(r => setTimeout(r, ms));
const auto = (el, region, steps, { hover = false, grow = [] } = {}) => {
  let on = false, mine = false, over = false, busy = false, i = 0; const said = $$('[aria-live=polite]', region); said.forEach(x => x.setAttribute('aria-live', 'off'));
  const free = () => on && !mine && !still.matches && !document.hidden, take = () => { if (!mine) { mine = true; said.forEach(x => x.setAttribute('aria-live', 'polite')); } };
  const go = async () => { if (busy) return; busy = true; while (free()) { if (hover && over) { await wait(250); continue; } const [ms, f] = steps[i]; i = (i + 1) % steps.length; await f(); for (const x of grow) x.style.minHeight = Math.max(parseFloat(x.style.minHeight) || 0, x.offsetHeight) + 'px'; for (let t = 0; t < ms && free(); t += 100) await wait(100); } busy = false; };
  ['pointerdown', 'keydown', 'focusin'].forEach(k => region.addEventListener(k, take)); region.addEventListener('pointerenter', e => { over = e.pointerType === 'mouse'; }); region.addEventListener('pointerleave', () => { over = false; });
  addEventListener('resize', () => grow.forEach(x => { x.style.minHeight = ''; })); document.addEventListener('visibilitychange', go); still.addEventListener('change', go);
  new IntersectionObserver(es => es.forEach(e => { on = e.isIntersecting; go(); }), { rootMargin: '-22% 0px' }).observe(el);
};

/* measured */
const race = $('#race'), tabs = (box, names, pick, attr = 'aria-selected') => { box.innerHTML = names.map((n, i) => `<button role="tab" ${attr}="${!i}" tabindex="${i ? -1 : 0}">${esc(n)}</button>`).join(''); const all = $$('button', box), go = i => { all.forEach((b, k) => { b.setAttribute(attr, k === i); b.tabIndex = k === i ? 0 : -1; }); return pick(i); }; all.forEach((b, i) => { b.onclick = () => go(i); b.onkeydown = e => { const d = { ArrowRight: 1, ArrowLeft: -1 }[e.key]; if (d) { const k = (i + d + all.length) % all.length; all[k].focus(); go(k); } }; }); return go; };
const showRace = i => { const r = RIVALS[i]; race.innerHTML = r.rows.map(([a, b, us, them, ut, tt, x]) => { const top = Math.max(us, them), d = 2.1; return `<div class="lap"><h3>${a}<small>${b}</small></h3><div class="lanes"><p class="lane us"><i style="--w:${us / top};--d:${d * us / top}s"></i><span>Micropod</span><b>${ut}</b></p><p class="lane"><i style="--w:${them / top};--d:${d * them / top}s"></i><span>${r.name}</span><b>${tt}</b></p></div><p class="times">${x}<small>faster</small></p></div>`; }).join(''); race.classList.remove('go'); void race.offsetWidth; if (raced) race.classList.add('go'); };
let raced = false; const rival = tabs($('#rivals'), RIVALS.map(r => r.name), showRace); auto(race, $('#compare'), [[6000, () => {}], ...RIVALS.map((_, i) => [6500, () => rival((i + 1) % RIVALS.length)])], { grow: [race] }); showRace(0); seen(race, () => { raced = true; race.classList.add('go'); });
$('#behind').innerHTML = BEHIND.map(([a, b]) => `<li><b>${a}</b> ${b}</li>`).join('');

/* the terminal types, then prints */
const term = $('#term'), out = $('pre', term); let run = 0;
const dress = l => l[0] === '#' ? `<s>${esc(l)}</s>` : l[0] === '$' ? `<u>$</u> <b>${esc(l.slice(2))}</b>` : l[0] === '>' ? `<u>›</u> <em>${esc(l.slice(2))}</em>` : esc(l);
const play = async i => { const me = ++run, L = TERM[i][1]; if (still.matches || !typed) { out.innerHTML = L.map(dress).join('\n'); return; } let done = ''; for (const l of L) { if (l[0] === '$') { for (let k = 2; k <= l.length; k += 2) { if (me !== run) return; out.innerHTML = done + dress(l.slice(0, k)) + '<span class="cur"></span>'; await wait(17); } await wait(230); } else await wait(l[0] === '>' ? 130 : 45); if (me !== run) return; done += dress(l) + '\n'; out.innerHTML = done; } out.innerHTML = done + '<u>$</u> <span class="cur"></span>'; };
let typed = false; const type = tabs($('.tabs', term), TERM.map(t => 'docker kind'.includes(t[0]) ? t[0] : 'docker ' + t[0]), play); play(0); seen(term, () => { typed = true; if (!still.matches) play(0); });
auto(term, term, TERM.map((_, i) => [4200, () => { typed = true; return type(i); }]), { hover: true });

/* one pod for each Docker API check */
const checks = $('#checks'); checks.innerHTML = '<i class="on"></i>'.repeat(259); const cells = $$('i', checks), num = $('#checkn');
if (!calm.matches) { cells.forEach(c => c.className = ''); seen(checks, () => { let n = 0; const step = () => { for (let k = 0; k < 3 && n < 259; k++, n++) { cells[n].className = 'now'; const c = cells[n]; setTimeout(() => c.className = 'on', 260); } num.textContent = n; if (n < 259) requestAnimationFrame(step); }; step(); }, '-8% 0px'); }

/* fork: pages of memory, shared until someone writes */
const cv = $('#pages'), g = cv.getContext('2d'), say = $('#forksay'), bFork = $('#dofork'), bWrite = $('#dowrite'), COLS = 28, ROWS = 20, N = COLS * ROWS; let kids = [], at = 0, busy = 0;
const place = (W, H) => { const phone = W < 620, pad = phone ? 18 : 30, big = phone ? { x: pad, y: pad + 22, w: W - pad * 2, h: H * .43 } : { x: pad, y: pad + 26, w: W * .36, h: H - pad * 2 - 26 }, n = 5, gap = phone ? 8 : 18, x0 = phone ? pad : big.x + big.w + W * .07, w = phone ? (W - pad * 2 - gap * 4) / 5 : (W - x0 - pad - gap * 2) / 3; return { big, kid: i => phone ? { x: x0 + i * (w + gap), y: big.y + big.h + 44, w, h: w * .9 } : { x: x0 + (i % 3) * (w + gap), y: pad + 26 + Math.floor(i / 3) * ((H - pad * 2 - 26 + 26) / 2), w, h: (H - pad * 2 - 26 - 30) / 2 } }; };
const sheet = (r, own, k, name, lit) => { const cw = r.w / COLS, ch = r.h / ROWS, q = Math.max(1, Math.min(cw, ch) * .24); g.globalAlpha = k; for (let i = 0; i < N; i++) { const d = own?.has(i); g.fillStyle = d ? '#3f9bff' : lit ? '#d9dbdd' : '#34373c'; if (lit && Math.abs(Math.sin(i * 12.9898) * 43758.5453 % 1) > .8) g.fillStyle = '#85888e'; g.fillRect(r.x + (i % COLS) * cw, r.y + Math.floor(i / COLS) * ch, cw - q, ch - q); } g.fillStyle = '#f2f3f1'; g.font = '560 15px "Mona Sans",Arial,sans-serif'; g.fillText(name, r.x, r.y - 11); g.globalAlpha = 1; };
const paint = () => { const b = cv.getBoundingClientRect(), d = Math.min(2, devicePixelRatio || 1); if (!b.width) return; if (cv.width !== Math.round(b.width * d)) { cv.width = Math.round(b.width * d); cv.height = Math.round(b.height * d); } g.setTransform(d, 0, 0, d, 0, 0); g.clearRect(0, 0, b.width, b.height); const L = place(b.width, b.height); for (let i = kids.length; i < 5; i++) { const r = L.kid(i); g.strokeStyle = 'rgb(255 255 255/.13)'; g.strokeRect(r.x + .5, r.y + .5, r.w - 1, r.h - 1); } sheet(L.big, null, 1, 'web', true); kids.forEach((k, i) => { const e = 1 - Math.pow(1 - k.t, 3), a = L.big, z = L.kid(i), r = { x: a.x + (z.x - a.x) * e, y: a.y + (z.y - a.y) * e, w: a.w + (z.w - a.w) * e, h: a.h + (z.h - a.h) * e }; sheet(r, k.own, .25 + .75 * e, e > .85 ? `fork ${i + 1}` : '', false); }); };
const move = now => { const dt = Math.min(.05, (now - at) / 1000); at = now; let live = false; for (const k of kids) { if (k.t < 1) { k.t = Math.min(1, k.t + dt * 1.6); live = true; } if (k.todo.length) { for (let i = 0; i < 4 && k.todo.length; i++) k.own.add(k.todo.pop()); live = true; } } paint(); busy = live ? requestAnimationFrame(move) : 0; }, wake = () => { if (still.matches) { for (const k of kids) { k.t = 1; k.todo.forEach(i => k.own.add(i)); k.todo = []; } paint(); } else if (!busy) { at = performance.now(); busy = requestAnimationFrame(move); } };
const state = () => { bFork.disabled = kids.length > 4; bWrite.disabled = !kids.length; };
bFork.onclick = () => { kids.push({ t: 0, own: new Set(), todo: [] }); say.textContent = kids.length === 1 ? 'Forked. It shares every page with web, so it has used no new memory. (Slowed down here so you can see it.)' : `${kids.length} forks, all sharing the same pages.`; state(); wake(); };
bWrite.onclick = () => { for (const k of kids) { const p = Math.floor(Math.random() * N); for (let i = 0; i < 46; i++) { const c = (p + (i % 9) + Math.floor(i / 9) * COLS + (Math.random() < .2 ? 90 : 0)) % N; if (!k.own.has(c)) k.todo.push(c); } } const n = kids.reduce((a, k) => a + k.own.size + new Set(k.todo).size, 0); say.textContent = `Each fork now keeps its own copy of what it changed, ${n.toLocaleString('en')} pages in all. web hasn’t changed.`; wake(); };
$('#reset').onclick = () => { kids = []; say.textContent = 'One machine, resting. Each square stands for a 16 KiB page.'; state(); wake(); }; state(); new ResizeObserver(paint).observe(cv); document.fonts?.ready.then(paint);
{ const f = () => { if (kids.length < 5) bFork.onclick(); }, w = () => bWrite.onclick(); auto(cv, $('.forks'), [[1100, () => $('#reset').onclick()], [800, f], [800, f], [2000, f], [2200, w], [900, f], [1500, f], [2200, w], [3600, w]], { grow: [say] }); }

/* the sideways row: swipe, drag or press the arrows */
const track = $('#track'); let from = null; const step = (d, loop) => { const c = $$('.slide', track), w = c[1].offsetLeft - c[0].offsetLeft; const end = track.scrollLeft + track.clientWidth > track.scrollWidth - 8; track.scrollBy({ left: loop && end ? -track.scrollWidth : d * w, behavior: still.matches ? 'auto' : 'smooth' }); };
$$('[data-go]').forEach(b => b.onclick = () => step(+b.dataset.go)); auto(track, $('#run'), [[3800, () => {}], [0, () => step(1, true)]], { hover: true }); track.onkeydown = e => { const d = { ArrowRight: 1, ArrowLeft: -1 }[e.key]; if (d) { e.preventDefault(); step(d); } };
track.addEventListener('pointerdown', e => { if (e.pointerType === 'mouse' && !e.button) from = { x: e.clientX, l: track.scrollLeft }; }); addEventListener('pointermove', e => { if (!from) return; if (Math.abs(e.clientX - from.x) > 4) track.classList.add('drag'); track.scrollLeft = from.l - (e.clientX - from.x); }); addEventListener('pointerup', () => { if (from) { from = null; track.classList.remove('drag'); } });

/* the app */
$('#appwin').innerHTML = app(); $('#tray').innerHTML = tray(); wire($('.desk'), { calm: still });
{ const desk = $('.desk'), nav = [...new Set($$('aside [data-nav]', desk).map(b => b.dataset.nav))], first = nav.indexOf('Workloads'), order = [...nav.slice(first), ...nav.slice(0, first)]; auto(desk, desk, order.map(n => [4600, () => $(`aside [data-nav="${n}"]`, desk)?.click()]), { hover: true }); }

/* tools */
const KIND = ['Only looks', 'Adds or starts', 'Can stop or delete'], cats = ['All', ...new Set(TOOLS.map(t => t[1]).sort())], list = $('#toollist'), call = $('#toolcall'), q = $('#toolq'), cbox = $('#toolcats'); let cat = 'All', chosen = 'sandbox_run';
cbox.innerHTML = cats.map(c => `<button aria-pressed="${c === 'All'}">${c}</button>`).join('');
const showCall = () => { const t = TOOLS.find(t => t[0] === chosen), args = Object.fromEntries(t[4].map(k => [k, '…'])); call.innerHTML = `<pre>{ "method": "tools/call",\n  "params": { "name": "<b>${t[0]}</b>",\n    "arguments": ${esc(JSON.stringify(args))} } }</pre>`; $$('button', list).forEach(b => b.setAttribute('aria-current', b.dataset.t === chosen)); };
const find = () => { const w = q.value.trim().toLowerCase(), hit = TOOLS.filter(t => (cat === 'All' || t[1] === cat) && (!w || (t[0] + ' ' + t[1] + ' ' + t[3]).toLowerCase().includes(w))); list.innerHTML = hit.length ? hit.map(t => `<button data-t="${t[0]}"><code>${t[0]}</code><small>${KIND[t[2]]}</small><span>${esc(t[3])}</span></button>`).join('') : '<p>No tool matches that. Try a shorter word.</p>'; list.scrollTop = 0; showCall(); };
q.oninput = find; cbox.onclick = e => { const b = e.target.closest('button'); if (!b) return; cat = b.textContent; $$('button', cbox).forEach(x => x.setAttribute('aria-pressed', x === b)); find(); }; list.onclick = e => { const b = e.target.closest('button'); if (b) { chosen = b.dataset.t; showCall(); } }; find();
{ const tour = ['sandbox_run', ...TOOLS.filter((t, i) => i % 9 === 4).map(t => t[0])]; auto(list, $('.tools'), tour.map(n => [2600, () => { chosen = n; showCall(); const b = $(`[data-t="${n}"]`, list); if (b) list.scrollTo?.({ top: list.scrollTop + b.getBoundingClientRect().top - list.getBoundingClientRect().top - 90, behavior: 'smooth' }); }]), { hover: true, grow: [call] }); }

/* secrets */
const flow = $('#flow'), send = b => { const ok = b.dataset.d === 'ok'; flow.dataset.d = b.dataset.d; $$('#dests button').forEach(x => x.setAttribute('aria-pressed', x === b)); $('#fmac').textContent = ok ? 'Swaps in the real token' : 'Refuses. Not on the allow list'; $('#fdest').textContent = ok ? 'api.github.com' : 'somewhere-else.example'; $('#fres').textContent = ok ? '200 OK' : 'Never sees the request'; }; $('#dests').onclick = e => { const b = e.target.closest('button'); if (b) send(b); };
auto(flow, $('#secrets'), $$('#dests button').map(b => [5400, () => send(b)]), { grow: $$('.fnode', flow) });

/* code, posts, copy */
const code = $('#code'), hl = t => esc(t).replace(/(^|\n)(#.*)/g, '$1<s>$2</s>').replace(/(&quot;.*?&quot;)/g, '<em>$1</em>').replace(/\b(import|from|const|let|try|await|for|in|func|curl)\b/g, '<b>$1</b>'), showCode = i => { $('pre', code).innerHTML = hl(CODE[i][1]); }, lang = tabs($('.tabs', code), CODE.map(c => c[0]), showCode); showCode(0); auto(code, code, CODE.map((_, i) => [5200, () => lang(i)]), { hover: true });
$('#posts').innerHTML = POSTS.map(([u, t, d]) => `<a href="blog/${u}/"><h3>${t}</h3><svg aria-hidden="true"><use href="#arrow"/></svg><p>${d}</p></a>`).join('');
document.addEventListener('click', async e => { const b = e.target.closest('[data-copy]'); if (!b) return; try { await navigator.clipboard.writeText(b.dataset.copy); b.textContent = 'Copied'; } catch { b.textContent = 'Select it'; } setTimeout(() => b.textContent = 'Copy', 1600); });

/* sections arrive */
$$('.head, .term, .lap, .checks, .nums, .behind, .tools, .cutpic, .flow, .posts, .desk, .forks, .slide').forEach(el => { if (el.getBoundingClientRect().top > innerHeight) { el.classList.add('rise'); seen(el, () => el.classList.add('in'), '0px 0px -8% 0px'); } });
