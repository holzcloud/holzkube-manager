// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

/**
 * Renders the pictures the README shows -- the banner and social card in
 * docs/brand, the screenshots in docs/screenshots -- and the app's home-screen
 * icons in web/public.
 *
 *   ./bin/task build && node web/scripts/readme-images.mjs
 *
 * The screens are the product's own -- the built daemon serving the embedded
 * bundle, a real session -- with every GET answered from web/fixtures/demo.json,
 * the same invented homelab the layout guard renders. The values that move
 * (usage, temperatures, the 24-hour history) are generated here so the charts
 * have a day behind them. Nothing in these pictures comes from a real cluster:
 * the repository is public (see CLAUDE.md), and a screenshot is the easiest
 * place for a real host name to slip back in.
 */
import { spawn } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { chromium } from 'playwright'

const root = fileURLToPath(new URL('../../', import.meta.url))
const shots = join(root, 'docs/screenshots')
const brand = join(root, 'docs/brand')
const F = JSON.parse(readFileSync(join(root, 'web/fixtures/demo.json'), 'utf8'))

// The demo fixture shows the hardened reading of the Host page (CPU and memory
// hidden by ProcSubset=pid), which is right for the tests and poor for a
// picture: here the unit shows everything. Done on F itself, so the history
// charts and the live values agree.
{
  const h = F['/api/v1/host']
  h.live.cpu.usage = { readable: true, value: 14.2 }
  h.live.cpu.per_core = { readable: true, value: [21.5, 12.0, 9.8, 13.4] }
  h.live.memory = {
    readable: true,
    value: {
      total_bytes: 8 * 1024 ** 3,
      used_bytes: Math.round(1.9 * 1024 ** 3),
      cache_bytes: Math.round(3.1 * 1024 ** 3),
      available_bytes: Math.round(6.1 * 1024 ** 3),
      swap_total_bytes: 2 * 1024 ** 3,
      swap_used_bytes: 0,
    },
  }
  h.service.version = '0.11.5'
}
const executablePath = process.env.CHROMIUM ?? undefined

const browser = await chromium.launch({ executablePath })

// --- brand ------------------------------------------------------------------

const mark = readFileSync(join(brand, 'holzkube-mark.svg'), 'utf8').replace(/<!--[\s\S]*?-->/, '')
// The mark is wider than it is tall; it is scaled to a width and keeps its
// own proportions, read from its width and height attributes.
const [, mw, mh] = mark.match(/width="([\d.]+)" height="([\d.]+)"/)
const sized = (w) => mark.replace(`width="${mw}" height="${mh}"`, `width="${w}" height="${Math.round((w * mh) / mw)}"`)
// Inlined: a page made with setContent has no origin that may read file://.
const font = `data:font/woff2;base64,${readFileSync(
  join(root, 'web/node_modules/@fontsource-variable/manrope/files/manrope-latin-wght-normal.woff2'),
).toString('base64')}`
const ground = `radial-gradient(55% 130% at 10% 25%, rgb(138 83 38 / .6), transparent 70%),
  radial-gradient(45% 100% at 92% 85%, rgb(107 63 122 / .32), transparent 70%), #0a0705`

async function card(file, width, height, body) {
  const page = await browser.newPage({ viewport: { width, height }, deviceScaleFactor: 2 })
  await page.setContent(`<!doctype html><meta charset="utf-8"><style>
    @font-face { font-family: Manrope; src: url(${font}) format("woff2"); font-weight: 200 800 }
    html, body { margin: 0; width: ${width}px; height: ${height}px; overflow: hidden }
    body { font-family: Manrope, sans-serif; color: #f6efe6; background: ${ground} }
    .t { font-weight: 760; letter-spacing: -.035em; line-height: 1 }
    .s { color: #d8c8b4 }
    .pills { display: flex; gap: 10px; flex-wrap: wrap }
    .pills span { font-size: 15px; font-weight: 600; color: #ef7a4d; padding: 6px 13px;
      border: 1px solid rgb(239 122 77 / .35); border-radius: 999px; background: rgb(239 122 77 / .08) }
  </style>${body}`)
  await page.evaluate(() => document.fonts.ready)
  await page.screenshot({ path: join(brand, file) })
  await page.close()
}

await card(
  'social.png',
  1280,
  640,
  `<div style="display:flex;flex-direction:column;align-items:center;justify-content:center;height:100%;gap:34px">
    <div style="width:220px;height:220px;display:grid;place-items:center">${sized(220)}</div>
    <div class="t" style="font-size:76px">holzkube-manager</div>
    <div class="s" style="font-size:26px">Talos Linux and Kubernetes, managed from one binary.</div>
  </div>`,
)

// The home-screen icon: the mark on the icon's tile colour, opaque, because iOS
// fills a transparent corner with black and Android masks to its own shape --
// so the tile of favicon.svg is not drawn here, the platform cuts its own. The
// mark stays inside the middle 64%, the safe zone of a maskable icon.
for (const [file, size] of [
  ['apple-touch-icon.png', 180],
  ['icon-192.png', 192],
  ['icon-512.png', 512],
]) {
  const page = await browser.newPage({ viewport: { width: size, height: size }, deviceScaleFactor: 1 })
  const inner = Math.round(size * 0.64)
  await page.setContent(`<!doctype html><style>html,body{margin:0;background:#140806}
    div{width:${size}px;height:${size}px;display:grid;place-items:center}</style>
    <div>${sized(inner)}</div>`)
  await page.screenshot({ path: join(root, 'web/public', file) })
  await page.close()
}

// --- screenshots -------------------------------------------------------------

const dir = await mkdtemp(join(tmpdir(), 'readme-images-'))
const port = 18600
const base = `http://127.0.0.1:${port}`
const daemon = spawn(
  join(root, 'bin/holzkube-managerd'),
  ['--insecure-http', '--listen', `127.0.0.1:${port}`, '--data-dir', dir, '--log-level', 'error'],
  { stdio: 'ignore' },
)
for (let i = 0; i < 100; i++) {
  try {
    if ((await fetch(`${base}/api/v1/system/status`)).ok) break
  } catch {}
  await new Promise((r) => setTimeout(r, 200))
}
const password = 'a-long-enough-passphrase-for-the-readme-1'
await fetch(`${base}/api/v1/setup`, {
  method: 'POST',
  headers: { 'Content-Type': 'application/json', 'X-Holzkube-Manager-CSRF': '1' },
  body: JSON.stringify({ username: 'operator', password }),
})

// A deterministic wobble, so two runs draw the same day.
const wave = (b, a, i, ph = 0) =>
  Math.max(0, b + a * Math.sin(i / 90 + ph) + a * 0.5 * Math.sin(i / 7 + ph * 2) + a * 0.2 * Math.sin(i * 1.7 + ph))

function history(url) {
  const range = url.searchParams.get('range') ?? '1h'
  const step = range === '1h' ? 15_000 : 60_000
  const n = range === '1h' ? 240 : range === '6h' ? 360 : 1440
  const end = Date.now() - 5_000
  const mk = (f) => Array.from({ length: n }, (_, i) => [end - (n - 1 - i) * step, Math.round(f(i) * 10) / 10])
  if (url.pathname === '/api/v1/host/history') return { range, step_seconds: step / 1000, from: '', to: '', series: hostHistory(n, mk) }
  const series = url.pathname.includes('/apps/')
    ? { cpu: mk((i) => wave(1300, 400, i)), memory: mk((i) => wave(1.9 * 2 ** 30, 1e8, i, 1)) }
    : Object.fromEntries([
        ['cpu', mk((i) => wave(22, 9, i))],
        ['memory', mk((i) => wave(36, 2, i, 1))],
        ['rx', mk((i) => wave(1.1e6, 6e5, i, 2))],
        ['tx', mk((i) => wave(2e5, 1e5, i, 3))],
        ['read', mk((i) => wave(2e6, 1.5e6, i, 4))],
        ['write', mk((i) => wave(8e5, 5e5, i, 5))],
        ...[0, 1, 2, 3, 4, 5].map((c) => [`core:${c}`, mk((i) => (c === 2 ? Math.min(100, wave(80, 8, i)) : wave(6, 4, i, c)))]),
        ...F['/api/v1/machines/m-cp-1/hardware'].temperatures.map((t) => [
          `temp:${t.chip}/${t.label}`,
          mk((i) => wave(t.celsius, 2, i)),
        ]),
      ])
  return { range, step_seconds: step / 1000, from: '', to: '', series }
}

/**
 * The host's history, from what the fixture's host can read: its unit hides
 * /proc/stat and /proc/meminfo, so there is no cpu, memory or core:* curve --
 * the page says "Not readable — no history" for those -- only the network and
 * the two temperatures. Each ends at the fixture's reading, cpu_thermal climbing
 * past its warning line in the last stretch, and a stretch in the middle has no
 * points at all (the daemon was stopped), so the picture shows how a pause is
 * drawn: a gap, not a line across it.
 */
function hostHistory(n, mk) {
  const host = F['/api/v1/host']
  const gapFrom = Math.round(n * 0.55)
  const gapTo = gapFrom + Math.max(32, Math.round(n / 36))
  const ending = (b, a, ph, last) => {
    const off = last - wave(b, a, n - 1, ph)
    return (i) => wave(b, a, i, ph) + off
  }
  const link = host.live.network.value.physical.find((l) => l.rx_bytes_per_sec !== null)
  const climb = (i) => Math.min(1, Math.max(0, (i - n * 0.9) / (n * 0.1))) ** 0.7
  const series = {
    rx: mk(ending(1.5e5, 6e4, 2, link.rx_bytes_per_sec)),
    tx: mk(ending(3.8e4, 1.4e4, 3, link.tx_bytes_per_sec)),
    // Both as percent, the way the sampler stores them.
    cpu: mk(ending(15, 9, 5, host.live.cpu.usage.value)),
    memory: mk(ending(24, 3, 6, (100 * host.live.memory.value.used_bytes) / host.live.memory.value.total_bytes)),
  }
  for (const t of host.live.sensors.value.temperatures) {
    const f =
      t.celsius >= t.warn_c
        ? (i) => ending(61, 2.5, 1, 61)(i) + (t.celsius - 61) * climb(i)
        : ending(t.celsius - 0.8, 0.8, 4, t.celsius)
    series[`temp:${t.chip}/${t.label}`] = mk(f)
  }
  for (const key of Object.keys(series)) series[key] = series[key].filter((_, i) => i < gapFrom || i >= gapTo)
  return series
}

function live(path, body) {
  const now = new Date().toISOString()
  // The fixture's second cluster has a certificate running out, which the
  // layout guard needs and a picture of every other screen does not.
  if (path === '/api/v1/clusters') {
    for (const c of body.clusters) {
      Object.assign(c, { certificate_warning: '', certificate_urgency: 'none' })
      if (c.client_cert_days_left < 60) Object.assign(c, { client_cert_days_left: 64, client_cert_not_after: '2026-11-22T08:00:00Z' })
      // The readings the cards show for the cluster's own certificates and the
      // nodes' configuration are moved to now, so "read" is always recent and a
      // difference is always a few hours old (short of the 24 h behind a banner).
      const ago = (h) => new Date(Date.now() - h * 3_600_000).toISOString()
      if (c.backup) {
        c.backup.last_success_at = c.backup.newest_at = ago(9)
        c.backup.age_seconds = 9 * 3600
      }
      if (c.node_certificates) {
        c.node_certificates.checked_at = ago(0.2)
        for (const it of c.node_certificates.items) it.not_after = new Date(Date.now() + it.days_left * 86_400_000).toISOString()
      }
      if (c.config_drift) {
        c.config_drift.checked_at = ago(0.5)
        for (const it of c.config_drift.items) {
          it.read_at = ago(0.5)
          if (it.since) it.since = ago(4)
        }
      }
    }
  }
  if (path.endsWith('/hardware')) body.observed_at = now
  // The host's reading, moved to now as a whole: every time in it keeps its
  // distance to the reading, so "measured 23 s ago" stays 23 s and the service
  // does not start after the machine booted.
  if (path === '/api/v1/host') {
    const shift = Date.now() - Date.parse(body.observed_at)
    const moved = (t) => new Date(Date.parse(t) + shift).toISOString()
    body.observed_at = moved(body.observed_at)
    body.service.started_at = moved(body.service.started_at)
    const size = body.service.data_dir.size
    if (size.readable) size.value.measured_at = moved(size.value.measured_at)
    // The update script has recorded a check (the fixture says it has not).
    body.service.update = {
      readable: true,
      value: { checked_at: moved('2026-09-28T09:00:03Z'), installed: '0.11.5', latest: '0.11.5', outcome: 'current' },
    }
  }
  if (path.includes('/kubernetes/apps')) body.collected_at = now
  if (path.endsWith('/wall')) {
    body.generated_at = now
    const end = Date.now()
    const day = (b, a, ph) =>
      Array.from({ length: 1440 }, (_, i) => [end - (1439 - i) * 60_000, Math.round(wave(b, a, i, ph) * 10) / 10])
    const hour = (b, a) => Array.from({ length: 240 }, (_, i) => [end - (239 - i) * 15_000, wave(b, a, i * 4)])
    body.trends = {
      cluster: { cpu: day(26, 9, 0), memory: day(47, 3, 1) },
      nodes: Object.fromEntries(body.nodes.map((n, k) => [n.name, hour(15 + k * 18, 5)])),
    }
  }
  return body
}

async function context(width, height, scale) {
  // en-US: the dates in the pictures read the same whatever the machine's locale.
  const c = await browser.newContext({ viewport: { width, height }, deviceScaleFactor: scale, locale: 'en-US' })
  await c.addInitScript(() => localStorage.setItem('holzkube-manager.theme', 'dark'))
  await c.route('**/api/v1/**', async (route) => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    if (url.pathname.endsWith('/history')) {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(history(url)) })
    }
    const body = F[url.pathname]
    if (body === undefined) return route.continue()
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(live(url.pathname, structuredClone(body))),
    })
  })
  const page = await c.newPage()
  await page.goto(`${base}/login`)
  await page.fill('#login-username', 'operator')
  await page.fill('#login-password', password)
  await page.click('button[type="submit"]')
  await page.waitForURL((u) => !u.pathname.startsWith('/login'))
  return { c, page }
}

// `through`: a selector the picture must reach to the bottom of. The window is
// made that tall, so the picture shows what a page says further down -- /host's
// curves sit below its notices and cards -- without a full page of everything.
async function shoot(page, route, file, { range, wait = 2500, through, top } = {}) {
  const viewport = page.viewportSize()
  await page.goto(base + route)
  await page.waitForTimeout(wait)
  if (range) {
    await page.getByRole('button', { name: range }).first().click()
    await page.waitForTimeout(2000)
  }
  if (through) {
    // Clicking the range button scrolls it into view; on a page taller than the
    // window that leaves the top -- /host's header and its actions -- out of
    // the picture. Measured from the top, so box.y is the page's own offset.
    await page.evaluate(() => {
      window.scrollTo(0, 0)
      for (const el of document.querySelectorAll('*')) if (el.scrollTop > 0) el.scrollTop = 0
    })
    const box = await page.locator(through).boundingBox()
    const height = Math.ceil(box.y + box.height + 16)
    if (height > viewport.height) {
      await page.setViewportSize({ width: viewport.width, height })
      await page.waitForTimeout(1000)
    }
  }
  if (top) {
    // The range button scrolls itself into view; start the picture at the top.
    await page.evaluate(() => {
      window.scrollTo(0, 0)
      for (const el of document.querySelectorAll('*')) if (el.scrollTop > 0) el.scrollTop = 0
    })
    await page.waitForTimeout(500)
  }
  await page.mouse.move(0, 0)
  await page.screenshot({ path: join(shots, file) })
  if (through) await page.setViewportSize(viewport)
}

const desk = await context(1440, 900, 1)
await shoot(desk.page, '/', 'dashboard.png')
await shoot(desk.page, '/clusters', 'clusters.png')
await shoot(desk.page, '/nodes/m-cp-1', 'node-hardware.png', { range: '24 h' })
// The Host page is taller than the window: a taller window shows all of it.
await desk.page.setViewportSize({ width: 1440, height: 1560 })
await shoot(desk.page, '/host', 'host.png', { range: '24 h', top: true })
await desk.page.setViewportSize({ width: 1440, height: 900 })
await desk.c.close()

const wall = await context(1600, 900, 1)
await shoot(wall.page, '/wall', 'wall.png', { wait: 4000 })
await wall.c.close()

// Three phone screens side by side, as one picture.
const phone = await context(390, 844, 2)
const phones = []
for (const route of ['/', '/nodes/m-cp-1', '/kubernetes/apps']) {
  await phone.page.goto(base + route)
  await phone.page.waitForTimeout(3000)
  phones.push((await phone.page.screenshot()).toString('base64'))
}
await phone.c.close()
// The pictures sit on the brand's warm ground rather than on nothing, so they
// read the same on GitHub's light and dark themes.
const ground2 = `radial-gradient(60% 70% at 15% 20%, rgb(239 122 77 / .28), transparent 70%),
  radial-gradient(50% 60% at 90% 90%, rgb(107 63 122 / .30), transparent 70%), #120a06`
const strip = await browser.newPage({ viewport: { width: 1400, height: 960 }, deviceScaleFactor: 1 })
await strip.setContent(`<!doctype html><style>
  html, body { margin: 0; width: 1400px; height: 960px; background: ${ground2}; border-radius: 28px }
  div { display: flex; gap: 48px; justify-content: center; align-items: center; height: 960px }
  img { width: 390px; height: 844px; border-radius: 40px; border: 10px solid #1d140c;
    box-shadow: 0 24px 50px rgb(0 0 0 / .5), 0 0 0 1.5px rgb(239 122 77 / .35) }
</style><div>${phones.map((b) => `<img src="data:image/png;base64,${b}">`).join('')}</div>`)
await strip.screenshot({ path: join(shots, 'phone.png'), omitBackground: true })

// The showcase: the dashboard in a window, and a phone in front of it showing
// the same screen -- one interface on a desk and in a hand.
const deskShot = readFileSync(join(shots, 'dashboard.png')).toString('base64')
const showcase = await browser.newPage({ viewport: { width: 1400, height: 860 }, deviceScaleFactor: 1 })
await showcase.setContent(`<!doctype html><style>
  html, body { margin: 0; width: 1400px; height: 860px; overflow: hidden; background: ${ground2}; border-radius: 28px }
  .win { position: absolute; left: 60px; top: 70px; width: 1060px; border-radius: 16px; overflow: hidden;
    border: 1px solid rgb(239 122 77 / .35); box-shadow: 0 30px 70px rgb(0 0 0 / .55) }
  .bar { height: 30px; background: #1d140c; display: flex; align-items: center; gap: 8px; padding-left: 14px }
  .bar i { width: 10px; height: 10px; border-radius: 50%; background: #4a3626; display: block }
  .win img { display: block; width: 100% }
  .ph { position: absolute; right: 70px; top: 150px; width: 300px; height: 650px; border-radius: 38px;
    border: 9px solid #1d140c; object-fit: cover; object-position: 0 0;
    box-shadow: 0 30px 60px rgb(0 0 0 / .6), 0 0 0 1.5px rgb(239 122 77 / .4) }
</style>
<div class="win"><div class="bar"><i></i><i></i><i></i></div><img src="data:image/png;base64,${deskShot}"></div>
<img class="ph" src="data:image/png;base64,${phones[0]}">`)
await showcase.screenshot({ path: join(shots, 'showcase.png'), omitBackground: true })
await showcase.close()
await strip.close()

// The banner: the family's arrangement (holzcloud-design, the same for every
// program) -- the app icon and the name, the sentence, a row of what it is with
// the first one filled, and the dashboard on a screen turned slightly towards
// the text. The screen is this daemon's own dashboard on the demo homelab,
// taken at 1440x900 and 5/3 so that it stays sharp at the size it is drawn.
const hero = await context(1440, 900, 5 / 3)
await hero.page.goto(base + '/')
await hero.page.waitForTimeout(3000)
await hero.page.mouse.move(0, 0)
const dashboard = (await hero.page.screenshot({ type: 'jpeg', quality: 90 })).toString('base64')
await hero.c.close()
const icon = readFileSync(join(root, 'web/public/favicon.svg'), 'utf8').replace(/<!--[\s\S]*?-->/g, '')
{
  const page = await browser.newPage({ viewport: { width: 1600, height: 400 }, deviceScaleFactor: 2 })
  await page.setContent(`<!doctype html><meta charset="utf-8"><style>
    @font-face { font-family: Manrope; src: url(${font}) format("woff2"); font-weight: 200 800 }
    * { margin: 0; box-sizing: border-box }
    html, body { width: 1600px; height: 400px; overflow: hidden }
    body { font-family: Manrope, sans-serif; color: #f6efe6; position: relative; display: flex; align-items: center;
      background: radial-gradient(520px 380px at 120px 80px, color-mix(in oklab, #ef7a4d 22%, transparent), transparent 70%),
        radial-gradient(600px 400px at 1300px 200px, color-mix(in oklab, #ef7a4d 10%, transparent), transparent 70%), #140806 }
    .t { font-weight: 780; letter-spacing: -.035em; line-height: 1 }
    .s { color: rgb(246 239 230 / .82); font-weight: 450 }
    .pills { display: flex; gap: 12px; flex-wrap: wrap }
    .pills span { font-size: 17px; font-weight: 600; padding: 8px 16px; border-radius: 999px; color: #ef7a4d;
      border: 1.5px solid color-mix(in oklab, #ef7a4d 45%, transparent); background: color-mix(in oklab, #ef7a4d 8%, transparent) }
    .pills span:first-child { background: #ef7a4d; color: #140806; border-color: #ef7a4d }
    .icon svg { width: 96px; height: 96px; display: block }
  </style>
  <div style="padding-left:80px;width:860px;flex:none">
    <div style="display:flex;align-items:center;gap:26px">
      <div class="icon" style="border-radius:22px;overflow:hidden;box-shadow:0 10px 30px rgb(0 0 0 / .45)">${icon}</div>
      <div class="t" style="font-size:72px">holzkube-manager</div>
    </div>
    <div class="s" style="font-size:25px;line-height:1.38;margin:20px 0 24px">Self-hosted management for Talos Linux and Kubernetes.<br>One binary, running beside your cluster.</div>
    <div class="pills"><span>Alpha</span><span>Talos Linux</span><span>Kubernetes</span><span>Single binary</span><span>Raspberry Pi 5</span></div>
  </div>
  <div style="position:absolute;right:30px;top:0;bottom:0;width:680px;perspective:1200px;display:flex;align-items:center;justify-content:center">
    <div style="width:540px;height:338px;border-radius:14px;overflow:hidden;transform:rotateY(-12deg) rotateX(5deg) rotateZ(.5deg);
      border:1px solid color-mix(in oklab, #ef7a4d 40%, transparent);
      box-shadow:-34px 40px 60px rgb(0 0 0 / .6), 0 0 0 6px color-mix(in oklab, #ef7a4d 8%, transparent)">
      <img src="data:image/jpeg;base64,${dashboard}" style="width:100%;height:100%;object-fit:cover;object-position:0 0;display:block">
    </div>
  </div>`)
  await page.evaluate(() => document.fonts.ready)
  await page.screenshot({ path: join(brand, 'banner.png') })
  await page.close()
}

await browser.close()
// The daemon writes its metrics history into `dir` on SIGTERM; removing the
// directory before it has exited races that write (ENOTEMPTY). A daemon that
// has already exited emits no 'exit' again, so that is checked first, as
// layout-audit.mjs does; and the bound's timer is unref'd, so that it does not
// hold the script open for its ten seconds once the daemon is gone.
const gone =
  daemon.exitCode !== null || daemon.signalCode !== null
    ? Promise.resolve()
    : new Promise((resolve) => daemon.once('exit', resolve))
daemon.kill()
await Promise.race([gone, new Promise((resolve) => setTimeout(resolve, 10_000).unref())])
await rm(dir, { recursive: true, force: true })
console.log('wrote docs/brand/{banner,social}.png, web/public/*.png and docs/screenshots/*.png')
