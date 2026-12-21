// `npm run og-assets`: draw, once and by hand, what the build needs to make share images and icons without a
// dependency: the blank share-image template (build/og/template.png: paper, the tiffin and the name, and a red tier
// under a cut along the foot; no title), the glyphs of the family's font (Geist) at the sizes the build sets titles in
// (build/og/glyphs.json: each glyph's coverage, advance with the face's tracking, and the kerning between pairs),
// mezze.sh's share image (mezze/public/og/home.png: the olive, the headline and the robot at rest), and the icons
// (favicon.ico with 16, 32 and 48 px pictures, apple-touch-icon.png at 180 px, icon-192.png and icon-512.png for
// site.webmanifest) for potluck.sh (public/) and mezze.sh (mezze/public/), from the marks in build/marks/. The
// small sizes use the flat tiffin and the toolbar olive, which stay clear at 16 px; the large ones the full marks on
// the apps' cream tile. Run it after the font, a mark or the template changes, and commit what it writes. It needs
// Chrome (CHROME names the binary). The build itself (build/share.mjs) runs on Node's standard library alone.
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { deflateSync } from "node:zlib";
import { fileURLToPath } from "node:url";
import { chrome, HTML, PUBLIC_DIR, run, serve, SITE_DIR } from "./chrome.mjs";
import { CHARS, FACES } from "./share.mjs";
import { HOME as MEZZE_HOME, PUBLIC_DIR as MEZZE_PUBLIC_DIR, SHARE_SIZE as MEZZE_SHARE_SIZE } from "./mezze.mjs";
import { OLIVE_SMALL_SVG, OLIVE_SVG, TIFFIN_FLAT_SVG, TIFFIN_SVG } from "./marks.mjs";

const OG_DIR = join(SITE_DIR, "build", "og");

// The apps' tile: cream, the same for Potluck and Mezze.
const TILE = "#FBF4E8";
// Each site's icons: the small mark (16 to 48 px), the full mark (on the tile), and the directory they go in.
const ICON_SETS = [
  { site: "potluck", small: TIFFIN_FLAT_SVG, large: TIFFIN_SVG, dir: PUBLIC_DIR },
  { site: "mezze", small: OLIVE_SMALL_SVG, large: OLIVE_SVG, dir: MEZZE_PUBLIC_DIR },
];

// The page Chrome runs: it draws everything on canvases and writes the result into the DOM as JSON, which
// --dump-dom prints once the time budget has let the fonts load.
function page() {
  return `<!doctype html><meta charset="utf-8">
<style>
@font-face{font-family:Geist;font-weight:100 900;src:url(/fonts/geist.woff2) format("woff2")}
</style>
<pre id="out">pending</pre>
<script>
const FACES = ${JSON.stringify(FACES)};
const CHARS = ${JSON.stringify(CHARS)};
const MARKS = ${JSON.stringify({ tiffin: TIFFIN_SVG, olive: OLIVE_SVG })};
const ICON_SETS = ${JSON.stringify(ICON_SETS.map(({ site, small, large }) => ({ site, small, large })))};
const TILE = ${JSON.stringify(TILE)};
const MEZZE = ${JSON.stringify({ size: MEZZE_SHARE_SIZE, headline: MEZZE_HOME.headline })};
const img = (src) => new Promise((ok, bad) => { const i = new Image(); i.onload = () => ok(i); i.onerror = bad; i.src = src; });
const svg = (s) => img("data:image/svg+xml," + encodeURIComponent(s));
const canvas = (w, h) => { const c = document.createElement("canvas"); c.width = w; c.height = h; return [c, c.getContext("2d")]; };
const grad = (g, x0, x1, stops) => { const l = g.createLinearGradient(x0, 0, x1, 0); stops.forEach(([o, c]) => l.addColorStop(o, c)); return l; };
// A tier along the foot of a picture, under a cut: a thin tapered sliver of the tier's colour, a paper gap, then
// the tier (the section edges on the sites, at rest).
function footTier(g, w, h, top, fill) {
  g.fillStyle = fill;
  g.beginPath(); g.moveTo(w, top - 4); g.quadraticCurveTo(w / 2, top + 18, 0, top - 10); g.lineTo(0, top - 7); g.quadraticCurveTo(w / 2, top + 22, w, top); g.closePath(); g.fill();
  g.beginPath(); g.moveTo(0, h); g.lineTo(0, top - 2); g.quadraticCurveTo(w / 2, top + 30, w, top + 12); g.lineTo(w, h); g.closePath(); g.fill();
}
async function main() {
  await Promise.all(FACES.map((f) => document.fonts.load(f.weight + " " + f.size + "px Geist", CHARS)));
  await document.fonts.load("680 54px Geist", "PotluckMeze");
  const out = { faces: {}, icons: {} };
  const tiffin = await svg(MARKS.tiffin), olive = await svg(MARKS.olive);

  // Potluck's template: paper, the tiffin and the name where the site's masthead has them, a red tier along the foot.
  const [t, g] = canvas(1200, 630);
  g.fillStyle = "#FBF6EC"; g.fillRect(0, 0, 1200, 630);
  g.drawImage(tiffin, 66, 50, 92, 92);
  g.fillStyle = "#1F1A14"; g.font = "680 54px Geist"; g.letterSpacing = "-2.4px"; g.textBaseline = "alphabetic"; g.fillText("Potluck", 162, 115);
  g.letterSpacing = "0px";
  footTier(g, 1200, 630, 604, grad(g, 0, 1200, [[0, "#8a1d13"], [0.58, "#d23a26"], [1, "#f26a3f"]]));
  out.template = t.toDataURL("image/png");

  // Each face: every glyph's coverage (alpha) cropped to its ink, its advance with the face's tracking, and the
  // kerning of every pair.
  for (const f of FACES) {
    const font = f.weight + " " + f.size + "px Geist";
    const track = (f.track || 0) * f.size;
    const cell = Math.ceil(f.size * 1.6), base = Math.ceil(f.size * 1.15);
    const [c, x] = canvas(cell, cell);
    x.font = font; x.fontKerning = "normal";
    const glyphs = {};
    for (const ch of CHARS) {
      x.clearRect(0, 0, cell, cell); x.fillStyle = "#000"; x.fillText(ch, Math.ceil(f.size * 0.2), base);
      const d = x.getImageData(0, 0, cell, cell).data;
      let x0 = cell, y0 = cell, x1 = -1, y1 = -1;
      for (let y = 0; y < cell; y++) for (let i = 0; i < cell; i++) if (d[(y * cell + i) * 4 + 3]) { x0 = Math.min(x0, i); x1 = Math.max(x1, i); y0 = Math.min(y0, y); y1 = Math.max(y1, y); }
      const w = x1 < 0 ? 0 : x1 - x0 + 1, h = x1 < 0 ? 0 : y1 - y0 + 1;
      const a = [];
      for (let y = 0; y < h; y++) for (let i = 0; i < w; i++) a.push(d[((y0 + y) * cell + x0 + i) * 4 + 3]);
      glyphs[ch] = { adv: Math.round((x.measureText(ch).width + track) * 100) / 100, dx: w ? x0 - Math.ceil(f.size * 0.2) : 0, dy: h ? y0 - base : 0, w, h, a: btoa(String.fromCharCode(...a)) };
    }
    const kern = {};
    for (const a of CHARS) for (const b of CHARS) {
      const k = x.measureText(a + b).width - x.measureText(a).width - x.measureText(b).width;
      if (Math.abs(k) >= 0.25) kern[a + b] = Math.round(k * 100) / 100;
    }
    out.faces[f.name] = { glyphs, kern };
  }

  // mezze.sh's share image: the olive and the name, the headline (its second half in the olive's green, as on the
  // page), the robot at rest on the right, and an olive tier along the foot.
  {
    const [W, H] = MEZZE.size;
    const [c, x] = canvas(W, H);
    x.fillStyle = "#FBF6EC"; x.fillRect(0, 0, W, H);
    footTier(x, W, H, 600, grad(x, 0, W, [[0, "#2b3b18"], [0.55, "#4d6a24"], [1, "#8a9e33"]]));
    const robot = await img("/mezze/robot.webp");
    const rh = 560, rw = Math.round(robot.width * rh / robot.height);
    x.drawImage(robot, W - rw - 40, 26, rw, rh);
    x.drawImage(olive, 70, 52, 80, 80);
    x.fillStyle = "#1F1A14"; x.font = "680 54px Geist"; x.letterSpacing = "-2.4px"; x.fillText("Mezze", 160, 112);
    x.font = "660 70px Geist"; x.letterSpacing = "-2.8px";
    const words = MEZZE.headline.split(" "), split = words.indexOf("without");
    const lines = [], max = W - rw - 120;
    let line = [];
    words.forEach((w, i) => { const next = [...line, w]; if (line.length && x.measureText(next.join(" ")).width > max) { lines.push(line); line = [w]; } else line = next; });
    lines.push(line);
    let n = 0;
    lines.forEach((ws, li) => {
      let pen = 80;
      ws.forEach((w, wi) => {
        const green = n++ >= split;
        x.fillStyle = green ? grad(x, 80, 640, [[0, "#2b3b18"], [0.45, "#4d6a24"], [1, "#7a9230"]]) : "#1F1A14";
        const text = (wi ? " " : "") + w;
        x.fillText(text, pen, 252 + li * 74);
        pen += x.measureText(text).width;
      });
    });
    out.mezzeShare = c.toDataURL("image/png");
  }

  // The icons: the small mark alone and clear at 16 to 48 px; at 180 px and up, the full mark on the cream tile
  // (square: iOS and Android round the corners themselves), as on the apps' icons.
  for (const set of ICON_SETS) {
    const small = await svg(set.small), large = await svg(set.large);
    out.icons[set.site] = {};
    for (const [name, size] of [["16", 16], ["32", 32], ["48", 48], ["apple-touch-icon", 180], ["icon-192", 192], ["icon-512", 512]]) {
      const [c, x] = canvas(size, size);
      x.imageSmoothingQuality = "high";
      if (size <= 48) x.drawImage(small, 0, 0, size, size);
      else { x.fillStyle = TILE; x.fillRect(0, 0, size, size); const m = size * 0.09; x.drawImage(large, m, m, size - 2 * m, size - 2 * m); }
      out.icons[set.site][name] = c.toDataURL("image/png");
    }
  }
  document.getElementById("out").textContent = JSON.stringify(out);
}
main().catch((e) => { document.getElementById("out").textContent = "error: " + e; });
</script>`;
}

const png = (dataUrl) => Buffer.from(dataUrl.slice(dataUrl.indexOf(",") + 1), "base64");

/** A .ico holding PNG pictures (Windows Vista and later, and every browser, read PNG entries). */
export function ico(pictures) {
  const head = Buffer.alloc(6 + 16 * pictures.length);
  head.writeUInt16LE(0, 0);
  head.writeUInt16LE(1, 2);
  head.writeUInt16LE(pictures.length, 4);
  let offset = head.length;
  pictures.forEach(({ size, data }, i) => {
    const e = 6 + 16 * i;
    head.writeUInt8(size >= 256 ? 0 : size, e);
    head.writeUInt8(size >= 256 ? 0 : size, e + 1);
    head.writeUInt16LE(1, e + 4); // colour planes
    head.writeUInt16LE(32, e + 6); // bits per pixel
    head.writeUInt32LE(data.length, e + 8);
    head.writeUInt32LE(offset, e + 12);
    offset += data.length;
  });
  return Buffer.concat([head, ...pictures.map((p) => p.data)]);
}

async function main() {
  const server = await serve({ "/": [HTML, page()], "/mezze/robot.webp": ["image/webp", readFileSync(join(MEZZE_PUBLIC_DIR, "img/robot.webp"))] });
  const work = mkdtempSync(join(tmpdir(), "og-assets-"));
  try {
    const dom = await run("og-assets", chrome("og-assets"), ["--headless=new", "--disable-gpu", `--user-data-dir=${join(work, "profile")}`,
      "--virtual-time-budget=10000", "--dump-dom", `http://127.0.0.1:${server.address().port}/`]);
    const missed = server.missed.filter((p) => p !== "/favicon.ico"); // Chrome asks for one on its own, before og-assets has drawn it
    const text = dom.match(/<pre id="out">([\s\S]*?)<\/pre>/)?.[1].replace(/&quot;/g, '"').replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&amp;/g, "&");
    if (!text || !text.startsWith("{")) throw new Error(`og-assets: the page did not finish: ${text?.slice(0, 200)}`);
    if (missed.length) throw new Error(`og-assets: the page asked for files this script does not serve: ${missed.join(", ")}`);
    const out = JSON.parse(text);
    writeFileSync(join(OG_DIR, "template.png"), png(out.template));
    // Each glyph's coverage is kept deflated, so the file stays small enough to read in a diff's summary.
    for (const face of Object.values(out.faces)) for (const g of Object.values(face.glyphs)) g.a = deflateSync(Buffer.from(g.a, "base64")).toString("base64");
    writeFileSync(join(OG_DIR, "glyphs.json"), `${JSON.stringify(out.faces)}\n`);
    writeFileSync(join(MEZZE_PUBLIC_DIR, "og/home.png"), png(out.mezzeShare));
    for (const { site, dir } of ICON_SETS) {
      const icons = out.icons[site];
      writeFileSync(join(dir, "favicon.ico"), ico(["16", "32", "48"].map((s) => ({ size: Number(s), data: png(icons[s]) }))));
      for (const name of ["apple-touch-icon", "icon-192", "icon-512"]) writeFileSync(join(dir, `${name}.png`), png(icons[name]));
    }
    console.log("og-assets: wrote build/og/template.png, build/og/glyphs.json, mezze/public/og/home.png, and favicon.ico, apple-touch-icon.png, icon-192.png, icon-512.png in public/ and mezze/public/");
  } finally {
    server.close();
    rmSync(work, { recursive: true, force: true });
  }
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  main().catch((e) => {
    console.error(e.message);
    process.exit(1);
  });
}
