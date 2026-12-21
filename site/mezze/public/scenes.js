// mezze.sh's scenes below the robot (index.html, .scene): they move the way the robot does. Each plate is the robot's
// own plate (img/props/, drawn by build/mezze-props.mjs): it turns at the robot's speed, sways a little at rest, and
// wobbles on a spring when the pointer pushes it (harder the faster it moves), then settles. Each beat also plays one
// short scene on a loop while it is on screen; with nothing on screen, nothing runs.
//
// A plate turns smoothly at any frame rate. Where WebGL works, it is drawn live, every frame, from the robot's own
// model (3d/robot.bin, the file the hero already loaded: its plates carry their own frame, so each is drawn upright and
// alone with the props' camera and robot.js's props shader, FS), into a small canvas over its still. Where it does not,
// the plate's sheet of turns (plate-<food>-turns.webp) is drawn instead, each frame a dissolve between the two turns on
// either side of its angle. Either way the plate starts at the still's own angle and eases up to speed, so nothing jumps
// when it comes alive, and when motion stops it fades back to its still.
//
// index.html loads this, as it loads robot.js, only when motion is welcome, and it starts after the page has loaded,
// when the browser is idle. A plate shows its still picture until its scene comes near; then it comes alive. If the
// reader turns reduced motion on, everything stops and goes back to as drawn; turned off again, it starts again.
import { paused as reduce } from "./motion.js";
import { COLS, SPECK, SPIN, TURNS } from "./plates.js";
import { FS, parse } from "./robot.js";

const clamp = (x, a, b) => Math.max(a, Math.min(b, x));
const ease = (x) => 1 - Math.pow(1 - clamp(x, 0, 1), 3);
const smooth = (x) => { x = clamp(x, 0, 1); return x * x * (3 - 2 * x); };
const q = (sel, root = document) => root.querySelector(sel);
class Spring { constructor(k = 90, d = 7) { this.x = 0; this.v = 0; this.to = 0; this.k = k; this.d = d; }
  step(dt) { this.v += (-this.k * (this.x - this.to) - this.d * this.v) * dt; this.x += this.v * dt; return this.x; } }
const ROWS = Math.ceil(TURNS / COLS);
const FADE = 0.3; // seconds: a live plate fades in over its still, still turning at the still's angle, then speeds up

// Every scene as drawn, to go back to when the reader turns reduced motion on.
const ATTRS = ["transform", "opacity", "stroke-dashoffset", "stroke", "class"];
const asDrawn = [...document.querySelectorAll(".scene, .scene *")].map((el) => ({ el, style: el.getAttribute("style"),
  attrs: ATTRS.map((a) => [a, el.getAttribute(a)]), text: el.classList.contains("htxt") ? el.textContent : null }));

// ---------- the live plates: one WebGL context draws them all ----------
// The props' camera (build/mezze-props.mjs's PLATE): a 220 by 160 picture, 1.1 world units high, looking down at 34
// degrees at the plate's middle.
const CAM = { w: 220, h: 160, ortho: 1.1, at: [0, 0, 0.12], elev: 34 };
const PVS = `attribute vec3 p; attribute vec3 n; attribute vec4 c;
uniform mat4 M, O, VP; uniform vec3 C; uniform float S;
varying vec3 vn; varying vec4 vc; varying vec3 vo;
void main(){ vec4 r = vec4(C + p * S, 1.0); vo = (O * r).xyz; vn = mat3(M) * n; vc = c; gl_Position = VP * (M * r); }`;
const mul = (a, b) => { const o = new Float32Array(16); for (let c = 0; c < 4; c++) for (let r = 0; r < 4; r++) { let s = 0; for (let k = 0; k < 4; k++) s += a[k * 4 + r] * b[c * 4 + k]; o[c * 4 + r] = s; } return o; };
const rotZ = (t) => { const c = Math.cos(t), s = Math.sin(t); return new Float32Array([c, s, 0, 0, -s, c, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1]); };
const nrm = (a) => { const l = Math.hypot(...a); return a.map((x) => x / l); };
// The inverse of a plate's frame: a turn and one scale (the robot holds its plates 1.08 times larger) and a move.
function invFrame(m) {
  const s2 = m[0] * m[0] + m[1] * m[1] + m[2] * m[2], o = new Float32Array(16);
  for (let r = 0; r < 3; r++) for (let c = 0; c < 3; c++) o[c * 4 + r] = m[r * 4 + c] / s2;
  for (let r = 0; r < 3; r++) o[12 + r] = -(o[r] * m[12] + o[4 + r] * m[13] + o[8 + r] * m[14]);
  o[15] = 1;
  return o;
}
// The props' camera, as build/mezze-props.mjs sets it: orthographic, z up, from the front and above.
function camera() {
  const e = CAM.elev * Math.PI / 180, z = [0, -Math.cos(e), Math.sin(e)], eye = CAM.at.map((x, i) => x + z[i] * 30);
  const cr = (a, b) => [a[1] * b[2] - a[2] * b[1], a[2] * b[0] - a[0] * b[2], a[0] * b[1] - a[1] * b[0]];
  const dot = (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
  const X = nrm(cr([0, 0, 1], z)), Y = cr(z, X);
  const view = [X[0], Y[0], z[0], 0, X[1], Y[1], z[1], 0, X[2], Y[2], z[2], 0, -dot(X, eye), -dot(Y, eye), -dot(z, eye), 1];
  const half = CAM.ortho / 2, aw = half * CAM.w / CAM.h, n = 0.1, f = 80;
  const proj = [1 / aw, 0, 0, 0, 0, 1 / half, 0, 0, 0, 0, -2 / (f - n), 0, 0, 0, -(f + n) / (f - n), 1];
  return { VP: mul(proj, view), toCam: z };
}
let live = null; // a promise of the renderer, or of null where there is no WebGL or no model
function renderer() {
  return live ||= (async () => {
    const canvas = document.createElement("canvas");
    const gl = canvas.getContext("webgl", { alpha: true, premultipliedAlpha: true, antialias: true, powerPreference: "low-power" });
    if (!gl) return null;
    let model;
    try {
      const res = await fetch("/3d/robot.bin");
      if (!res.ok) return null;
      model = parse(await res.arrayBuffer());
    } catch { return null; }
    try {
      const sh = (t, src) => { const o = gl.createShader(t); gl.shaderSource(o, src); gl.compileShader(o); if (!gl.getShaderParameter(o, gl.COMPILE_STATUS)) throw new Error(gl.getShaderInfoLog(o)); return o; };
      const prog = gl.createProgram();
      gl.attachShader(prog, sh(gl.VERTEX_SHADER, PVS)); gl.attachShader(prog, sh(gl.FRAGMENT_SHADER, FS)); gl.linkProgram(prog);
      if (!gl.getProgramParameter(prog, gl.LINK_STATUS)) return null;
      const U = Object.fromEntries(["M", "O", "VP", "C", "S", "L", "F", "V", "SPK", "PX"].map((n) => [n, gl.getUniformLocation(prog, n)]));
      const A = { p: gl.getAttribLocation(prog, "p"), n: gl.getAttribLocation(prog, "n"), c: gl.getAttribLocation(prog, "c") };
      const buf = (data, target = gl.ARRAY_BUFFER) => { const b = gl.createBuffer(); gl.bindBuffer(target, b); gl.bufferData(target, data, gl.STATIC_DRAW); return b; };
      const foods = {};
      const add = (m) => { for (const p of m.parts) if (p.plate?.food && p.plate.local && !foods[p.plate.food]) {
        foods[p.plate.food] = { O: invFrame(p.plate.local), q: m.quant, n: p.idx.length, pos: buf(p.pos), nor: buf(p.nor), col: buf(p.col), idx: buf(p.idx, gl.ELEMENT_ARRAY_BUFFER) };
      } };
      add(model);
      // The plates the robot does not carry (3d/plates.bin, from build/mezze-props.mjs), fetched only if the page
      // shows one.
      if ([...document.querySelectorAll(".dish[data-food]")].some((el) => !foods[el.dataset.food])) {
        try { const res = await fetch("/3d/plates.bin"); if (res.ok) add(parse(await res.arrayBuffer())); } catch { /* their sheets do */ }
      }
      if (!Object.keys(foods).length) return null; // an older model, without the plates' frames: the sheets do
      const { VP, toCam } = camera(), { lights } = model;
      gl.useProgram(prog);
      gl.uniformMatrix4fv(U.VP, false, VP);
      gl.uniform3fv(U.L, nrm(lights.sun)); gl.uniform3fv(U.F, nrm(lights.fill)); gl.uniform3fv(U.V, toCam);
      gl.uniform1f(U.SPK, SPECK);
      for (const k of Object.values(A)) gl.enableVertexAttribArray(k);
      gl.enable(gl.DEPTH_TEST);
      let lost = false;
      canvas.addEventListener("webglcontextlost", (e) => { e.preventDefault(); lost = true; });
      return {
        has: (food) => !lost && !!foods[food],
        // Draws one plate at an angle into a 2D canvas of w by h device pixels.
        draw(food, angle, ctx, w, h) {
          const f = foods[food];
          if (lost || !f) return false;
          if (canvas.width < w || canvas.height < h) { canvas.width = Math.max(canvas.width, w); canvas.height = Math.max(canvas.height, h); }
          gl.viewport(0, 0, w, h);
          gl.clearColor(0, 0, 0, 0); gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
          gl.uniform1f(U.PX, CAM.ortho / h);
          gl.uniform3fv(U.C, f.q.centre); gl.uniform1f(U.S, f.q.scale);
          gl.uniformMatrix4fv(U.O, false, f.O);
          gl.uniformMatrix4fv(U.M, false, mul(rotZ(angle), f.O));
          gl.bindBuffer(gl.ARRAY_BUFFER, f.pos); gl.vertexAttribPointer(A.p, 3, gl.SHORT, true, 0, 0);
          gl.bindBuffer(gl.ARRAY_BUFFER, f.nor); gl.vertexAttribPointer(A.n, 3, gl.BYTE, true, 0, 0);
          gl.bindBuffer(gl.ARRAY_BUFFER, f.col); gl.vertexAttribPointer(A.c, 4, gl.UNSIGNED_BYTE, true, 0, 0);
          gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, f.idx);
          gl.drawElements(gl.TRIANGLES, f.n, gl.UNSIGNED_SHORT, 0);
          ctx.clearRect(0, 0, w, h);
          ctx.drawImage(canvas, 0, canvas.height - h, w, h, 0, 0, w, h);
          return true;
        },
      };
    } catch { return null; }
  })();
}

// ---------- a turning plate: its still, then live or its sheet, in a canvas over the still ----------
// A turner draws an element's plate at an angle. It sizes its canvas from a ResizeObserver, never in a frame.
const sizes = new ResizeObserver((es) => es.forEach((e) => {
  const t = e.target.turner, b = e.contentBoxSize?.[0], dpr = Math.min(devicePixelRatio || 1, 2);
  if (!t || !b) return;
  t.w = Math.max(1, Math.round(b.inlineSize * dpr)); t.h = Math.max(1, Math.round(b.blockSize * dpr));
  t.cv.width = t.w; t.cv.height = t.h; t.dirty = true;
}));
function turner(el) {
  const cv = document.createElement("canvas");
  cv.dataset.made = "";
  cv.setAttribute("aria-hidden", "true");
  cv.style.cssText = `position:absolute;inset:0;width:100%;height:100%;opacity:0;transition:opacity ${FADE}s;pointer-events:none`;
  const t = { el, cv, ctx: cv.getContext("2d"), w: 0, h: 0, mode: null, sheet: null, age: 0, shown: false };
  cv.turner = t;
  el.append(cv);
  sizes.observe(cv);
  return t;
}
// The turn of the sheet at an angle, as a dissolve between the turns either side of it, drawn with "lighter" so the
// two weights add up to the picture exactly (no dip in its opacity half way).
function drawSheet(t, angle) {
  const u = ((angle / (Math.PI * 2)) % 1 + 1) % 1 * TURNS, i = Math.floor(u) % TURNS, j = (i + 1) % TURNS, f = u - Math.floor(u);
  const img = t.sheet, fw = img.naturalWidth / COLS, fh = img.naturalHeight / ROWS, { ctx, w, h } = t;
  ctx.clearRect(0, 0, w, h);
  ctx.globalCompositeOperation = "lighter";
  for (const [k, a] of [[i, 1 - f], [j, f]]) {
    if (a < 0.002) continue;
    ctx.globalAlpha = a;
    ctx.drawImage(img, (k % COLS) * fw, Math.floor(k / COLS) * fh, fw, fh, 0, 0, w, h);
  }
  ctx.globalAlpha = 1; ctx.globalCompositeOperation = "source-over";
}
function show(t, angle, dt) {
  if (!t.mode || !t.w) return;
  if (t.mode === "live") { if (!live3d.draw(t.el.dataset.food, angle, t.ctx, t.w, t.h)) return useSheet(t); }
  else drawSheet(t, angle);
  if (!t.shown) {
    t.shown = true;
    t.cv.style.opacity = 1;
    // Once the canvas covers it, the still under it goes, so a turned plate never shows the still's pick or rim.
    t.hide = setTimeout(() => { t.el.style.backgroundImage = "none"; }, FADE * 1000 + 50);
  }
  t.age += dt;
}
let live3d = null;
// Brings a plate to life: live where WebGL works, else its sheet once it has loaded.
function wakeTurner(t) {
  if (t.mode || t.waking) return;
  t.waking = true;
  renderer().then((r) => {
    t.waking = false;
    if (reduce.matches || !t.cv.isConnected) return;
    if (r && r.has(t.el.dataset.food)) { live3d = r; t.mode = "live"; }
    else useSheet(t);
  });
}
function useSheet(t) {
  t.mode = null;
  const src = `/img/props/plate-${t.el.dataset.food}-turns.webp`, img = new Image();
  img.onload = () => { if (reduce.matches || !t.cv.isConnected) return; t.sheet = img; t.mode = "sheet"; };
  img.src = src;
}
// The speed a plate turns at: nothing while it fades in over its still, then eased up to speed.
const speedUp = (t) => smooth((t.age - FADE) / 0.6);

// ---------- plates ----------
const plates = [...document.querySelectorAll(".dish")].map((el) => {
  // Every plate starts at its still's own angle (0), so the first live frame is the still.
  const p = { el, tilt: new Spring(60, 4.5), bob: new Spring(140, 9), phase: Math.random() * 9, spin: 0,
    dir: Math.random() < 0.5 ? -1 : 1, picture: el.closest(".scene"), t: null };
  let last = null;
  el.addEventListener("pointermove", (e) => {
    if (reduce.matches) return;
    if (last) { p.tilt.v += clamp((e.clientX - last.x) * 6, -160, 160); p.bob.v += clamp((e.clientY - last.y) * 4, -80, 80); }
    last = { x: e.clientX, y: e.clientY };
  });
  el.addEventListener("pointerleave", () => { last = null; });
  el.addEventListener("pointerdown", () => { if (reduce.matches) return; p.tilt.v += p.dir * 140; p.bob.v -= 90; });
  return p;
});
function drawPlate(p, t, dt) {
  const sway = (Math.sin(t * 1.05 + p.phase) + 0.6 * Math.sin(t * 2.4 + p.phase)) * 1.4;
  const a = clamp(p.tilt.x + sway, -14, 14);
  if (p.t) show(p.t, p.spin, dt);
  p.el.style.transform = `translateY(${clamp(p.bob.x, -8, 8).toFixed(2)}px) rotate(${a.toFixed(2)}deg)`;
}
function wakePlate(p) {
  if (!p.t) p.t = turner(p.el);
  wakeTurner(p.t);
}

// ---------- helpers for the scenes ----------
const swings = [...document.querySelectorAll(".tk")].map((g) => ({ g, px: +g.dataset.px, py: +g.dataset.py, rest: +g.dataset.rest,
  s: new Spring(30, 2.2), phase: Math.random() * 9, picture: g.closest(".scene") }));
const drawSwing = (w, t, dy = 0) => w.g.setAttribute("transform", `translate(0 ${dy.toFixed(2)}) rotate(${(w.rest + w.s.x + Math.sin(t * 1.3 + w.phase) * 0.8).toFixed(2)} ${w.px} ${w.py})`);
// A pop: something that scales on a spring (x = -1 is gone, 0 is full size). SVG groups scale about data-cx/cy.
const pop = (el) => ({ el, s: new Spring(180, 11), svg: el instanceof SVGElement, draw() {
  const k = Math.max(0, 1 + this.s.x);
  if (this.svg) { const cx = +this.el.dataset.cx, cy = +this.el.dataset.cy; this.el.setAttribute("transform", `translate(${cx} ${cy}) scale(${k.toFixed(3)}) translate(${-cx} ${-cy})`); }
  else this.el.style.transform = `scale(${k.toFixed(3)})`;
} });
const onScreen = new Set();
const pictures = document.querySelectorAll(".scene");
const scenes = [];
const scene = (name, fn) => { const sec = q(`[data-beat="${name}"]`); if (sec) scenes.push({ sec, picture: q(".scene", sec), fn, t0: null }); };
const swung = new Set();

// The pass: the heat lamps breathe.
scene("pass", (t, sec) => { q(".lamps", sec).setAttribute("opacity", (0.75 + 0.25 * Math.sin(t * 1.7)).toFixed(3)); });

// Mail: a new note drops onto the rail and knocks its neighbours; the idle plate gets its one line.
const mailSec = q('[data-beat="mail"]');
const mailSwings = swings.filter((w) => mailSec.contains(w.g));
mailSwings.forEach((w) => swung.add(w));
const newTk = mailSwings.find((w) => w.g.classList.contains("new"));
const inbox = pop(q(".inbox", mailSec)), drop = new Spring(120, 10);
const idle = plates.find((p) => p.el.classList.contains("idle"));
let mailStage = -1, knocked = false;
scene("mail", (t, sec, dt, fresh) => {
  if (fresh) mailStage = -1;
  const T = 7, u = t % T, stage = u < 1.3 ? 0 : u < 6.2 ? 1 : 2;
  if (stage !== mailStage) {
    mailStage = stage;
    if (stage === 0) { drop.x = -170; drop.v = 0; knocked = false; inbox.s.x = -1; inbox.s.v = 0; inbox.s.to = -1; }
    if (stage === 1) { inbox.s.to = 0; inbox.s.v = 4; idle.bob.v -= 70; idle.tilt.v += 60; }
    if (stage === 2) { inbox.s.to = -1; }
  }
  drop.step(dt);
  if (!knocked && drop.x > -4) { knocked = true; mailSwings.forEach((w) => { if (w !== newTk) w.s.v += (w.px < newTk.px ? -1 : 1) * 45; }); newTk.s.v += 30; }
  const fade = u > 6.2 ? 1 - ease((u - 6.2) / 0.6) : 1;
  newTk.g.setAttribute("opacity", fade.toFixed(3));
  inbox.s.step(dt); inbox.draw();
  mailSwings.forEach((w) => { w.s.step(dt); drawSwing(w, t, w === newTk ? drop.x - (1 - fade) * 30 : 0); });
});

// The claim: Leo's agent claims, claims again, stalls; the timer runs out; Ana's agent picks it up.
const leaseSec = q('[data-beat="lease"]');
const ring = q(".ring", leaseSec), C = 578;
const lp = plates.find((p) => p.el.classList.contains("lp"));
const holder = pop(q(".holder", leaseSec)), notice = pop(q(".notice", leaseSec));
const steps = [...leaseSec.querySelectorAll(".st")];
let leaseStage = -1;
const setHolder = (txt, dot, dashed) => { q(".htxt", leaseSec).textContent = txt; q(".hdot", leaseSec).style.background = dot; q(".holder", leaseSec).classList.toggle("dash", dashed); };
notice.s.x = -1; notice.s.to = -1; notice.draw();
scene("lease", (t, sec, dt, fresh) => {
  if (fresh) leaseStage = -1;
  const T = 11, u = t % T;
  let fill, stage;
  if (u < 0.4) { fill = ease(u / 0.4); stage = 0; }
  else if (u < 3) { fill = 1 - 0.45 * (u - 0.4) / 2.6; stage = 0; }
  else if (u < 3.35) { fill = 0.55 + 0.45 * ease((u - 3) / 0.35); stage = 1; }
  else if (u < 7) { fill = 1 - (u - 3.35) / 3.65; stage = 1; }
  else if (u < 8.2) { fill = 0; stage = 2; }
  else if (u < 8.7) { fill = ease((u - 8.2) / 0.5); stage = 3; }
  else { fill = 1 - 0.2 * (u - 8.7) / 2.3; stage = 3; }
  if (stage !== leaseStage) {
    leaseStage = stage;
    steps.forEach((r, i) => r.style.background = i === stage ? "#EBD8DC" : "#fff");
    if (stage === 0) { setHolder("Leo's agent", "#8FA338", false); lp.el.classList.remove("grey"); holder.s.x = -0.6; notice.s.to = -1; }
    if (stage === 1) { lp.bob.v -= 120; lp.tilt.v += 60; holder.s.v = 3; }
    if (stage === 2) { setHolder("free to claim", "#CFC6B5", true); lp.el.classList.add("grey"); lp.tilt.v -= 160; holder.s.x = -0.4; notice.s.to = 0; notice.s.x = -1; }
    if (stage === 3) { setHolder("Ana's agent", "#3A2A22", false); lp.el.classList.remove("grey"); lp.bob.v -= 140; holder.s.x = -0.7; }
  }
  if (leaseStage === 1 && u > 5.2) q(".htxt", leaseSec).textContent = "Leo's agent, stalled";
  ring.setAttribute("stroke-dashoffset", (C * (1 - fill)).toFixed(1));
  ring.setAttribute("stroke", fill < 0.2 && stage < 3 ? "#D23A26" : "#6E2E3F");
  holder.s.step(dt); holder.draw(); notice.s.step(dt); notice.draw();
});

// The phone: the question arrives, a thumb taps Approve, the receipt prints, the stamp lands.
const askSec = q('[data-beat="ask"]');
const qcard = q(".q", askSec), thumb = q(".thumb", askSec), ripple = q(".ripple", askSec), receipt = q(".receipt", askSec);
const approve = pop(q(".approve", askSec)), stamp = pop(q(".stamp", askSec));
const qy = new Spring(120, 9), ry = new Spring(70, 9);
let askStage = -1;
scene("ask", (t, sec, dt, fresh) => {
  if (fresh) askStage = -1;
  const T = 9, u = t % T, stage = u < 1.9 ? 0 : u < 2.4 ? 1 : u < 4.3 ? 2 : u < 8.3 ? 3 : 4;
  if (stage !== askStage) {
    askStage = stage;
    if (stage === 0) { qy.x = 30; qy.v = 0; ry.x = -250; ry.to = -250; ry.v = 0; stamp.s.x = -1; stamp.s.to = -1; stamp.s.v = 0; }
    if (stage === 1) { approve.s.x = -0.12; approve.s.v = 0; }
    if (stage === 2) { ry.to = 0; }
    if (stage === 3) { stamp.s.x = 0.9; stamp.s.to = 0; stamp.s.v = 0; ry.v += 120; }
  }
  qy.step(dt); ry.step(dt); approve.s.step(dt); stamp.s.step(dt);
  const fin = stage === 4 ? 1 - ease((u - 8.3) / 0.6) : 1;
  qcard.style.transform = `translateY(${qy.x.toFixed(2)}px)`;
  qcard.style.opacity = (Math.min(1, u / 0.4) * fin).toFixed(3);
  thumb.style.opacity = u > 1.4 && u < 2.9 ? Math.min(1, (u - 1.4) / 0.3, (2.9 - u) / 0.3).toFixed(3) : 0;
  thumb.style.transform = `translate(${u < 2 ? ((2 - u) * 20).toFixed(1) : 0}px, ${u > 1.9 && u < 2.1 ? -4 : u < 1.9 ? ((1.9 - u) * 30).toFixed(1) : 0}px)`;
  const r = u > 2 && u < 2.8 ? (u - 2) / 0.8 : 0;
  ripple.style.transform = `scale(${(1 + r * 9).toFixed(2)})`; ripple.style.opacity = r ? (1 - r).toFixed(3) : 0;
  receipt.setAttribute("transform", `translate(0 ${ry.x.toFixed(2)})`); receipt.setAttribute("opacity", fin.toFixed(3));
  approve.draw(); stamp.draw(); stamp.el.setAttribute("opacity", (stage >= 3 ? fin : 0).toFixed(3));
});

// Sessions: the lid of the session that needs you rattles until you attach, then lifts; the running one steams.
const runSec = q('[data-beat="run"]');
const lid = q(".lid", runSec), puffs = q(".puffs", runSec);
const lidA = new Spring(70, 6), lidY = new Spring(70, 7), rattle = new Spring(500, 7);
const puffList = [];
let runStage = -1, nextPuff = 0, nextRattle = 0;
scene("run", (t, sec, dt, fresh) => {
  if (fresh) { runStage = -1; nextPuff = 0; nextRattle = 0; puffList.splice(0).forEach((p) => p.c.remove()); }
  const T = 7, u = t % T, stage = u < 2.4 ? 0 : u < 5.4 ? 1 : 2;
  if (stage !== runStage) { runStage = stage; lidA.to = stage === 1 ? -26 : 0; lidY.to = stage === 1 ? -26 : 0; if (stage === 2) rattle.v += 60; }
  if (stage === 0 && t > nextRattle) { nextRattle = t + 0.5; rattle.v += (Math.random() < 0.5 ? -1 : 1) * 90; }
  lidA.step(dt); lidY.step(dt); rattle.step(dt);
  lid.style.transform = `translate(${(lidY.x * 0.3).toFixed(2)}px, ${(lidY.x - Math.abs(rattle.x) * 0.25).toFixed(2)}px) rotate(${(lidA.x + rattle.x * 0.5).toFixed(2)}deg)`;
  if (t > nextPuff) { nextPuff = t + 0.7; const c = document.createElementNS("http://www.w3.org/2000/svg", "circle"); c.dataset.made = ""; puffs.appendChild(c); puffList.push({ c, b: t, x: (Math.random() - 0.5) * 10 }); }
  for (let i = puffList.length - 1; i >= 0; i--) {
    const p = puffList[i], a = t - p.b;
    if (a > 2.2 || a < 0) { p.c.remove(); puffList.splice(i, 1); continue; }
    p.c.setAttribute("cy", (118 - a * 28).toFixed(1)); p.c.setAttribute("cx", (212 + p.x + Math.sin(a * 3 + p.x) * 5).toFixed(1));
    p.c.setAttribute("r", (4 + a * 4).toFixed(1)); p.c.setAttribute("opacity", (0.9 * (1 - a / 2.2)).toFixed(3));
  }
});

// Machines: little plates (notes, claims, sessions) travel the paths between the computers; the code card swings.
const machSec = q('[data-beat="mach"]');
const arcs = ["#arcA", "#arcB", "#arcC"].map((s) => q(s, machSec));
const lens = arcs.map((a) => a.getTotalLength());
const box = q(".packets", machSec);
// The little plates are made when the scene starts and removed when everything goes back to as drawn.
const packets = [];
let lastKick = 0;
scene("mach", (t, sec, dt, fresh) => {
  if (fresh) lastKick = 0;
  if (!packets.length) ["olives", "cheese", "grapes", "olives", "grapes", "cheese"].forEach((food, i) => {
    const el = document.createElement("div"); el.className = "at dish"; el.dataset.food = food; el.dataset.made = "";
    el.style.cssText = "--w:52;--h:37.8;opacity:0;pointer-events:none;background-image:none";
    box.appendChild(el);
    const tn = turner(el);
    wakeTurner(tn);
    packets.push({ el, t: tn, arc: i % 3, off: i / 6, speed: 0.12 + (i % 2) * 0.03, spin: i });
  });
  packets.forEach((p) => {
    const f = (t * p.speed + p.off) % 1, pt = arcs[p.arc].getPointAtLength(f * lens[p.arc]);
    p.el.style.setProperty("--x", (pt.x - 26).toFixed(1)); p.el.style.setProperty("--y", (pt.y - 19.5 + Math.sin(t * 6 + p.off * 9) * 1.5).toFixed(1));
    p.el.style.opacity = Math.min(1, f * 10, (1 - f) * 10).toFixed(3);
    p.spin += SPIN * dt * 1.5; show(p.t, p.spin, dt);
  });
  if (Math.floor(t / 5) !== lastKick) { lastKick = Math.floor(t / 5); swings.forEach((w) => { if (sec.contains(w.g)) w.s.v += 50; }); }
});

// ---------- the loop: runs only while a scene is on screen and motion is welcome ----------
let raf = 0, prev = 0, elapsed = 0;
function frame(now) {
  raf = 0;
  if (reduce.matches) return;
  if (document.hidden || !onScreen.size) return;
  const dt = clamp((now - prev) / 1000, 0, 0.05); prev = now;
  elapsed += dt;
  const t = elapsed;
  for (const p of plates) {
    if (!onScreen.has(p.picture)) continue;
    p.tilt.step(dt); p.bob.step(dt);
    if (p.t?.shown) p.spin += SPIN * p.dir * dt * speedUp(p.t) * (1 + Math.min(2, Math.abs(p.tilt.v) * 0.01));
    drawPlate(p, t, dt);
  }
  for (const s of scenes) {
    if (!onScreen.has(s.picture)) { s.t0 = null; continue; }
    const fresh = s.t0 === null;
    if (fresh) s.t0 = t;
    s.fn(t - s.t0, s.sec, dt, fresh);
  }
  swings.forEach((w) => { if (!swung.has(w) && onScreen.has(w.picture)) { w.s.step(dt); drawSwing(w, t); } });
  raf = requestAnimationFrame(frame);
}
function wake() {
  if (raf || document.hidden || reduce.matches || !onScreen.size) return;
  prev = performance.now();
  raf = requestAnimationFrame(frame);
}

// Back to as drawn: every attribute and style the scenes changed, the stills instead of the live plates, nothing made.
// The live plates fade back to their stills first, so a plate never pops from where it had turned to.
let fading = 0;
function asBefore() {
  cancelAnimationFrame(raf); raf = 0;
  for (const p of plates) if (p.t) { clearTimeout(p.t.hide); p.el.style.backgroundImage = ""; p.t.cv.style.opacity = 0; }
  clearTimeout(fading);
  fading = setTimeout(restore, FADE * 1000 + 50);
}
function restore() {
  if (!reduce.matches) return; // motion came back while fading: carry on from here
  for (const { el, style, attrs, text } of asDrawn) {
    if (style === null) el.removeAttribute("style"); else el.setAttribute("style", style);
    for (const [a, v] of attrs) if (v === null) el.removeAttribute(a); else el.setAttribute(a, v);
    if (text !== null) el.textContent = text;
  }
  document.querySelectorAll(".scene [data-made]").forEach((el) => { if (el.turner) sizes.unobserve(el); el.remove(); });
  packets.length = 0; puffList.length = 0;
  for (const p of plates) { p.t = null; p.spin = 0; p.tilt.x = p.tilt.v = p.bob.x = p.bob.v = 0; }
  for (const w of swings) w.s.x = w.s.v = 0;
  for (const s of scenes) s.t0 = null;
}

// What is near comes alive; what is on screen moves.
const near = new IntersectionObserver((es) => es.forEach((e) => {
  if (e.isIntersecting && !reduce.matches) plates.forEach((p) => { if (p.picture === e.target) wakePlate(p); });
}), { rootMargin: "150px 0px" });
const seen = new IntersectionObserver((es) => {
  es.forEach((e) => e.isIntersecting ? onScreen.add(e.target) : onScreen.delete(e.target));
  wake();
});
document.addEventListener("visibilitychange", () => {
  if (!document.hidden) return wake();
  cancelAnimationFrame(raf);
  raf = 0;
});
reduce.addEventListener("change", () => {
  document.documentElement.classList.toggle("animated", !reduce.matches);
  if (reduce.matches) return asBefore();
  clearTimeout(fading);
  // Back from a pause before the fade finished: the plates that are still alive show again where they were.
  for (const p of plates) if (p.t?.shown) { p.t.cv.style.opacity = 1; p.t.hide = setTimeout(() => { p.el.style.backgroundImage = "none"; }, FADE * 1000 + 50); }
  for (const el of pictures) { near.unobserve(el); near.observe(el); }
  wake();
});
// Observe the art itself. On phones the accompanying text can fill a screen on its own.
const start = () => {
  document.documentElement.classList.toggle("animated", !reduce.matches);
  pictures.forEach((el) => { near.observe(el); seen.observe(el); });
};
const whenIdle = (fn) => (window.requestIdleCallback ? requestIdleCallback(fn, { timeout: 1500 }) : setTimeout(fn, 200));
if (document.readyState === "complete") whenIdle(start);
else addEventListener("load", () => whenIdle(start), { once: true });
