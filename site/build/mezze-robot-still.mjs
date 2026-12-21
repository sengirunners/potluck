// `node build/mezze-robot-still.mjs`: draws mezze/public/img/robot.webp, the still the page shows before the live robot
// starts and for good without WebGL or with reduced motion. It is the live robot's own first frame: the page itself
// (robot.js and 3d/robot.bin) in a headless Chrome, its clock held at the first frame, the picture's 880 x 960 drawn
// twice over and halved, on a transparent ground (`cwebp -q 86 -alpha_q 100 -m 6`). Run it by hand after
// build/mezze-robot.py or robot.js's shader changes, and commit what it writes. It needs cwebp and Google Chrome (or
// CHROME=<path>).
//
// The page's clock is a virtual one (CLOCK below): requestAnimationFrame runs only when the script says, so a frame is
// the same on every run and machine. Tools that film the page frame by frame use the same clock.
import { spawn, spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { extname, join, normalize } from "node:path";
import { fileURLToPath } from "node:url";

const SITE_DIR = fileURLToPath(new URL("..", import.meta.url));
const CHROME = process.env.CHROME || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const TYPES = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".webp": "image/webp", ".png": "image/png",
  ".svg": "image/svg+xml", ".woff2": "font/woff2", ".bin": "application/octet-stream", ".json": "application/json", ".ico": "image/x-icon" };

// A static server for a site's public folder, on a free port.
export function serve(root) {
  const server = createServer((req, res) => {
    let path = normalize(decodeURIComponent(new URL(req.url, "http://x").pathname));
    if (path.endsWith("/")) path += "index.html";
    try {
      const body = readFileSync(join(root, path));
      res.writeHead(200, { "content-type": TYPES[extname(path)] || "application/octet-stream" });
      res.end(body);
    } catch {
      res.writeHead(404); res.end();
    }
  });
  return new Promise((r) => server.listen(0, "127.0.0.1", () => r({ url: `http://127.0.0.1:${server.address().port}/`, close: () => server.close() })));
}

// The virtual clock, installed before any of the page's scripts: performance.now and requestAnimationFrame follow
// __advance(ms); requestIdleCallback runs at once; Math.random is seeded, so the plates' phases are the same each run.
export const CLOCK = `(() => {
  let now = 0, id = 0, seed = 7;
  const q = [];
  performance.now = () => now;
  window.requestAnimationFrame = (cb) => { q.push([++id, cb]); return id; };
  window.cancelAnimationFrame = (i) => { const k = q.findIndex((x) => x[0] === i); if (k >= 0) q.splice(k, 1); };
  window.requestIdleCallback = (cb) => setTimeout(() => cb({ didTimeout: false, timeRemaining: () => 50 }), 0);
  Math.random = () => ((seed = (seed * 16807) % 2147483647) - 1) / 2147483646;
  window.__frames = () => q.length;
  window.__advance = (ms) => { now += ms; for (const [, cb] of q.splice(0)) cb(now); };
})();`;

// A headless Chrome page, driven over its DevTools protocol with Node's own WebSocket.
export async function openChrome(dir) {
  const chrome = spawn(CHROME, ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${dir}`, "--no-first-run",
    "--hide-scrollbars", "--use-angle=swiftshader", "--enable-unsafe-swiftshader", "about:blank"], { stdio: ["ignore", "ignore", "pipe"] });
  const browserWs = await new Promise((resolve, reject) => {
    let err = "";
    chrome.stderr.on("data", (b) => { err += b; const m = err.match(/DevTools listening on (ws:\S+)/); if (m) resolve(m[1]); });
    chrome.on("exit", () => reject(new Error(`Chrome exited: ${err.slice(-400)}`)));
    chrome.on("error", (e) => reject(new Error(`could not start Chrome at ${CHROME} (${e.message}); set CHROME=<path>`)));
  });
  const port = new URL(browserWs).port;
  const pages = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
  const ws = new WebSocket(pages.find((p) => p.type === "page").webSocketDebuggerUrl);
  await new Promise((r, j) => { ws.onopen = r; ws.onerror = j; });
  let id = 0;
  const waiting = new Map(), events = new Map();
  ws.onmessage = (m) => {
    const msg = JSON.parse(m.data);
    if (msg.id) { waiting.get(msg.id)?.(msg); waiting.delete(msg.id); }
    else events.get(msg.method)?.splice(0).forEach((f) => f(msg.params));
  };
  const send = (method, params = {}) => new Promise((resolve, reject) => {
    const n = ++id;
    waiting.set(n, (msg) => (msg.error ? reject(new Error(`${method}: ${msg.error.message}`)) : resolve(msg.result)));
    ws.send(JSON.stringify({ id: n, method, params }));
  });
  const once = (method) => new Promise((r) => { if (!events.has(method)) events.set(method, []); events.get(method).push(r); });
  const evaluate = async (expression) => {
    const r = await send("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true });
    if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || JSON.stringify(r.exceptionDetails));
    return r.result.value;
  };
  await send("Page.enable");
  return {
    send, evaluate,
    // Opens a page at a size, with the virtual clock, and waits for its load event.
    async open(url, { width, height, scale = 1, transparent = false, script = CLOCK }) {
      await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: scale, mobile: false });
      if (transparent) await send("Emulation.setDefaultBackgroundColorOverride", { color: { r: 0, g: 0, b: 0, a: 0 } });
      await send("Page.addScriptToEvaluateOnNewDocument", { source: script });
      const loaded = once("Page.loadEventFired");
      await send("Page.navigate", { url });
      await loaded;
    },
    // A PNG of a page rectangle in CSS pixels, at the page's scale.
    async shot(clip) {
      const r = await send("Page.captureScreenshot", { format: "png", clip: { ...clip, scale: 1 } });
      return Buffer.from(r.data, "base64");
    },
    close: () => new Promise((r) => {
      ws.close();
      if (chrome.exitCode !== null || chrome.signalCode !== null) return r();
      chrome.once("exit", r); chrome.kill();
    }),
  };
}

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// Waits (in real time, giving the page's observers and idle callbacks their turns) until a test in the page is true.
export async function until(page, test, what, ms = 20000) {
  for (const t0 = Date.now(); Date.now() - t0 < ms; await sleep(50)) {
    if (await page.evaluate(test)) return;
    await page.evaluate("window.__advance && window.__frames() ? (__advance(0), 0) : 0");
  }
  throw new Error(`timed out waiting for ${what}`);
}

async function main() {
  const tmp = mkdtempSync(join(tmpdir(), "mezze-still-"));
  const site = await serve(join(SITE_DIR, "mezze/public"));
  let page;
  try {
    page = await openChrome(join(tmp, "chrome"));
    await page.open(site.url, { width: 1400, height: 1200, scale: 2, transparent: true });
    // The picture alone at its own size: everything else hidden, the page's ground clear, the live canvas shown at once.
    await page.evaluate(`(() => { const s = document.createElement("style");
      s.textContent = "html,body{background:transparent!important}body *{visibility:hidden!important}" +
        ".stage{position:fixed!important;left:200px;top:100px;width:880px!important;margin:0!important;visibility:visible!important}" +
        ".stage canvas{visibility:visible!important;opacity:1!important;transition:none!important}.stage *:not(canvas){visibility:hidden!important}";
      document.head.append(s); })()`);
    await until(page, "!!document.querySelector('.stage canvas') && document.querySelector('.stage').classList.contains('live')", "the live robot");
    const r = await page.evaluate("(() => { const b = document.querySelector('.stage img').getBoundingClientRect(); return [b.left, b.top, b.width, b.height]; })()");
    if (Math.abs(r[2] - 880) > 0.5 || Math.abs(r[3] - 960) > 0.5) throw new Error(`the picture is ${r[2]} x ${r[3]}, not 880 x 960`);
    // The first frame (t = 0): the picture's pose exactly. The robot has drawn it; nothing has advanced the clock.
    const png = join(tmp, "robot.png");
    writeFileSync(png, await page.shot({ x: r[0], y: r[1], width: 880, height: 960 }));
    const out = join(SITE_DIR, "mezze/public/img/robot.webp");
    const w = spawnSync("cwebp", ["-quiet", "-q", "86", "-alpha_q", "100", "-m", "6", "-resize", "880", "960", png, "-o", out]);
    if (w.status !== 0 || w.error) throw new Error(`cwebp failed: ${w.error?.message || w.stderr}`);
    console.log("robot still:", readFileSync(out).length, "bytes");
  } finally {
    await page?.close();
    site.close();
    rmSync(tmp, { recursive: true, force: true });
  }
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  try {
    await main();
  } catch (e) {
    console.error(`mezze-robot-still: ${e.message}`);
    process.exitCode = 1;
  }
}
