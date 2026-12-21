// The live robot's design and motion (mezze/public/robot.js, its model mezze/public/3d/robot.bin from
// build/mezze-robot.py, and its still, img/robot.webp). The page's own checks on the robot are in mezze.test.js.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const PUBLIC_DIR = fileURLToPath(new URL("../mezze/public/", import.meta.url));
const R = await import("../mezze/public/robot.js");
const SRC = readFileSync(join(PUBLIC_DIR, "robot.js"), "utf8");
const buf = readFileSync(join(PUBLIC_DIR, "3d/robot.bin"));
const model = R.parse(buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.length));
const byName = Object.fromEntries(model.parts.map((p) => [p.name, p]));
const DEG = Math.PI / 180;

// Steps one joint as a page would at `fps` frames a second, for `secs` seconds; returns its angle each frame.
function run(J, fps, secs, each = () => {}) {
  const out = [], dt = 1 / fps;
  for (let f = 0; f < Math.round(secs * fps); f++) {
    for (let i = 0, n = R.substeps(dt); i < n; i++) { R.step(J, dt / n); each(J, dt / n); }
    out.push([...J.a]);
  }
  return out;
}
const crossings = (xs) => xs.slice(1).filter((x, i) => Math.sign(x) !== Math.sign(xs[i]) && Math.abs(x) > 1e-4).length;

test("the model carries the face, the antenna and the warm rim light the motion and shading use", () => {
  assert.equal(byName.eyes?.parent, "head");
  assert.equal(byName.antenna?.parent, "head");
  const { up, right } = byName.eyes.face;
  for (const v of [up, right]) assert.ok(Math.abs(Math.hypot(...v) - 1) < 1e-3, "unit vectors");
  assert.ok(Math.abs(up[0] * right[0] + up[1] * right[1] + up[2] * right[2]) < 1e-3, "up is square to right");
  assert.ok(up[2] > 0.9, "the face's up is nearly the world's: the head rolls only a little");
  for (const k of ["rim", "rimColor"]) assert.equal(model.lights[k]?.length, 3, k);
  assert.equal(model.shadows[0].follow, "root", "the foot's shadow moves with the robot");
  for (const p of model.parts) if (R.JOINTS[p.name]) assert.ok(p.pivot, `${p.name} turns about a pivot`);
  assert.ok(buf.length < 256 * 1024, `the model is ${buf.length} bytes`);
});

test("plates keep their authored pose during the fade, then ease up to speed", () => {
  const plates = model.parts.filter((p) => p.plate);
  assert.ok(plates.length > 0);
  for (const plate of plates) assert.equal(plate.spin, 0);
  assert.equal(R.plateSpeed(0), 0);
  assert.equal(R.plateSpeed(0.4), 0);
  const full = R.plateSpeed(1);
  assert.ok(Math.abs(full) > 0);
  assert.equal(R.plateSpeed(0.65), full / 2);
  assert.equal(R.plateSpeed(5), full);
});

test("every plate carries its food and its own frame, so the lower page can draw it upright and alone", () => {
  const foods = model.parts.filter((p) => p.plate).map((p) => p.plate.food).sort();
  assert.deepEqual(foods, ["bravas", "cheese", "grapes", "olives", "prawns", "toast"]);
  for (const p of model.parts.filter((q) => q.plate)) {
    const m = p.plate.local, at = [0, 1, 2].map((r) => m[r] * 0 + m[4 + r] * 0 + m[8 + r] * 0.1 + m[12 + r]);
    at.forEach((x, i) => assert.ok(Math.abs(x - p.plate.centre[i]) < 1e-3, `${p.plate.food}: its frame puts the props' centre at its centre`));
    const z = [m[8], m[9], m[10]], s = Math.hypot(...z);
    z.forEach((x, i) => assert.ok(Math.abs(x / s - p.plate.axis[i]) < 1e-3, `${p.plate.food}: its frame's up is its axis`));
  }
});

test("3d/plates.bin carries the plates the robot does not, upright in their own frames, for scenes.js", async () => {
  const { FOODS } = await import("../build/mezze-props.mjs");
  const pb = readFileSync(join(PUBLIC_DIR, "3d/plates.bin"));
  const extra = R.parse(pb.buffer.slice(pb.byteOffset, pb.byteOffset + pb.length));
  const carried = model.parts.filter((p) => p.plate).map((p) => p.plate.food);
  assert.deepEqual([...carried, ...extra.parts.map((p) => p.plate.food)].sort(), [...FOODS].sort(), "every plate has a model, once");
  for (const p of extra.parts) assert.deepEqual(p.plate.local, [1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1]);
  assert.ok(FOODS.length >= 7, "at least seven kinds of plate");
  assert.ok(pb.length < 96 * 1024, `plates.bin is ${pb.length} bytes`);
});

test("the shader is matte with the speckle fixed to the model: no gloss, and the same props shader in stills and live", () => {
  for (const u of ["uniform float SPK", "varying vec3 vo"]) assert.ok(R.FS.includes(u), `FS has ${u}`);
  assert.ok(!/pow\(max\(dot\(N, H\)/.test(R.FS), "no specular lobe");
});

test("the still matches the live robot's aspect ratio, with transparency", () => {
  const img = readFileSync(join(PUBLIC_DIR, "img/robot.webp"));
  assert.equal(img.toString("ascii", 12, 16), "VP8X");
  assert.ok(img[20] & 0x10, "alpha");
  assert.deepEqual([1 + img.readUIntLE(24, 3), 1 + img.readUIntLE(27, 3)], [880, 960]);
  assert.deepEqual(model.size.map((x) => x / model.size[1]), [880 / 960, 1]);
  assert.ok(img.length < 120 * 1024, `the still is ${img.length} bytes`);
});

test("a pushed body settles like a body: one soft overshoot at most, then still within two seconds", () => {
  for (const kind of ["root", "kick", "body", "arm_l", "arm_r", "head"]) {
    const J = R.joint(kind);
    J.v = [2, -1.5, kind === "head" ? 1 : 0];
    const path = run(J, 60, 3);
    for (let i = 0; i < 3; i++) assert.ok(crossings(path.map((a) => a[i])) <= 2, `${kind}[${i}] rings`);
    const at2 = path[120];
    assert.ok(Math.max(...at2.map(Math.abs)) < 0.2 * DEG, `${kind} still moving after 2 s: ${at2}`);
  }
});

test("plates wobble a little longer than the body but come to rest, and the antenna boings then stops", () => {
  for (const [kind, rest] of [["plate", 6], ["antenna", 4]]) {
    const J = R.joint(kind);
    J.v = [3, 3, 0];
    const path = run(J, 60, rest + 1, kind === "plate" ? R.slide : () => {});
    assert.ok(crossings(path.map((a) => a[0])) >= 3, `${kind} should wobble, not just settle`);
    assert.ok(Math.max(...path[rest * 60].map(Math.abs)) < 0.3 * DEG, `${kind} still moving after ${rest} s`);
  }
});

test("a push towards a limit is cushioned: it slows before the hard stop instead of hitting it", () => {
  for (const kind of Object.keys(R.JOINTS)) {
    const J = R.joint(kind), max = R.JOINTS[kind].max;
    // As hard as would carry a free spring about one and a half times past the limit.
    J.v = [1.5 * max * Math.sqrt(R.JOINTS[kind].k), 0, 0];
    let hits = 0, peak = 0;
    run(J, 60, 1.5, (j) => { peak = Math.max(peak, Math.abs(j.a[0])); if (Math.abs(j.a[0]) >= max - 1e-12) hits++; });
    assert.equal(hits, 0, `${kind} hit its hard limit`);
    assert.ok(peak > R.SOFT * max, `${kind}: the push reaches the cushion (${peak / max})`);
  }
});

test("the motion is the same at 30, 60 and 144 frames a second", () => {
  const paths = [30, 60, 144].map((fps) => {
    const J = R.joint("body");
    J.v = [1.2, 0.8, 0];
    const p = run(J, fps, 1.5);
    return [0.25, 0.5, 1, 1.5].map((s) => p[Math.round(s * fps) - 1][0]);
  });
  for (const p of paths.slice(1)) p.forEach((a, i) => assert.ok(Math.abs(a - paths[0][i]) < 0.4 * DEG, `${a} vs ${paths[0][i]}`));
  assert.equal(R.substeps(1 / 60), 4);
  assert.equal(R.substeps(1 / 240), 1);
  assert.equal(R.substeps(0.05), 12, "a long frame (the page caps one at 50 ms) is still taken in small steps");
});

test("the idle life is smooth and bounded, and starts from the picture's pose exactly", () => {
  let worst = 0, jump = 0;
  for (let t = 0; t < 120; t += 1 / 240) {
    const a = R.drift(t, 3), b = R.drift(t + 1 / 240, 3);
    worst = Math.max(worst, Math.abs(a));
    jump = Math.max(jump, Math.abs(b - a));
  }
  assert.ok(worst <= 1, "drift stays in [-1, 1]");
  assert.ok(jump < 0.02, `drift is smooth: ${jump} in 1/240 s`);
  // A blink: open before and after, shut at its middle, never a jump.
  assert.equal(R.blink(-0.01), 0);
  assert.equal(R.blink(0.2), 0);
  assert.ok(R.blink(0.085) > 0.99);
  for (let x = 0; x < 0.2; x += 0.001) assert.ok(Math.abs(R.blink(x + 0.001) - R.blink(x)) < 0.04);
  assert.equal(R.easeIn(0, 2), 0, "no idle motion on the first frame");
  assert.equal(R.easeIn(-1, 2), 0);
  assert.equal(R.easeIn(5, 2), 1);
});

test("the props keep their light: FS is the shared shader, and only the robot's own shader adds the rim and glow", () => {
  for (const u of ["RL", "RC", "uniform float G"]) assert.ok(!R.FS.includes(u), `FS has ${u}`);
  assert.ok(Buffer.byteLength(SRC) < 40 * 1024);
});

test("WebGL only starts on screen, after page load, and while motion is enabled", async (t) => {
  const { paused } = await import("../mezze/public/motion.js");
  const stage = { querySelector: () => ({}) };
  const page = new EventTarget();
  let visible, requests = 0;
  const doc = Object.assign(new EventTarget(), {
    readyState: "loading",
    hidden: false,
    querySelector: () => stage,
    createElement() {
      return { setAttribute() {}, getContext() { requests++; return null; } };
    },
  });
  const globals = {
    document: doc,
    window: { requestIdleCallback: (fn) => fn() },
    addEventListener: page.addEventListener.bind(page),
    IntersectionObserver: class {
      constructor(callback) { visible = (isIntersecting) => callback([{ isIntersecting }]); }
      observe(el) { assert.equal(el, stage); }
    },
  };
  for (const [key, value] of Object.entries(globals)) {
    const old = Object.getOwnPropertyDescriptor(globalThis, key);
    t.after(() => old ? Object.defineProperty(globalThis, key, old) : delete globalThis[key]);
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  const pause = (matches) => {
    paused.matches = matches;
    paused.dispatchEvent(new Event("change"));
  };
  await import("../mezze/public/robot.js?browser");
  visible(true);
  pause(false);
  assert.equal(requests, 0);
  visible(false);
  doc.readyState = "complete";
  page.dispatchEvent(new Event("load"));
  assert.equal(requests, 0);
  doc.hidden = true;
  visible(true);
  assert.equal(requests, 0);
  pause(true);
  doc.hidden = false;
  doc.dispatchEvent(new Event("visibilitychange"));
  assert.equal(requests, 0);
  pause(false);
  assert.equal(requests, 1, "attempt WebGL, leaving the poster when the context is unavailable");
  pause(true);
});
