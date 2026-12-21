// mezze.sh's live robot: the robot of Mezze's picture, drawn with WebGL from /3d/robot.bin (written by
// build/mezze-robot.py), balancing its six plates. At rest it is alive but calm: it breathes, shifts its weight,
// pumps its arms a little to keep the plates turning, glances about and blinks, and its antenna follows its head a
// beat late. The pointer is a hand that can touch it: the part it touches (an arm, the head, a plate, the body) is
// pushed the way the pointer moves, harder the faster it moves, and every joint springs back and settles. The plates
// tilt, slide and wobble on their sticks but never fall: every angle and slide is limited. Its eyes, then its head,
// turn towards a pointer nearby. The first frame is the picture's pose exactly, and life fades in from there.
//
// It never blocks the page: it starts after the load event, when the browser is idle, and only when the picture is
// on screen. Until its first frame, and for good when there is no WebGL, when the reader prefers reduced motion, or
// without script, the picture (img/robot.webp, the same pose) stays.
import { paused as reduce } from "./motion.js";
import { SPIN } from "./plates.js"; // radians a second: the plates turn on their sticks

const browser = typeof document !== "undefined";
const stage = browser ? document.querySelector(".stage") : null;
const img = stage?.querySelector("img");

// ---------- small 4x4 matrix helpers (column-major, as WebGL takes them) ----------
const I = () => new Float32Array([1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1]);
function mul(a, b) {
  const o = new Float32Array(16);
  for (let c = 0; c < 4; c++) for (let r = 0; r < 4; r++) {
    let s = 0;
    for (let k = 0; k < 4; k++) s += a[k * 4 + r] * b[c * 4 + k];
    o[c * 4 + r] = s;
  }
  return o;
}
const T = (x, y, z) => { const m = I(); m[12] = x; m[13] = y; m[14] = z; return m; };
function R(ax, ay, az, t) {
  const l = Math.hypot(ax, ay, az) || 1, x = ax / l, y = ay / l, z = az / l, c = Math.cos(t), s = Math.sin(t), k = 1 - c;
  return new Float32Array([x * x * k + c, y * x * k + z * s, z * x * k - y * s, 0, x * y * k - z * s, y * y * k + c, z * y * k + x * s, 0,
    x * z * k + y * s, y * z * k - x * s, z * z * k + c, 0, 0, 0, 0, 1]);
}
const about = (p, m) => mul(T(p[0], p[1], p[2]), mul(m, T(-p[0], -p[1], -p[2])));
// The inverse of a rigid transform (rotation and translation only, which is all this file makes).
function rigidInverse(m) {
  const o = I();
  for (let r = 0; r < 3; r++) for (let c = 0; c < 3; c++) o[c * 4 + r] = m[r * 4 + c];
  for (let r = 0; r < 3; r++) o[12 + r] = -(o[r] * m[12] + o[4 + r] * m[13] + o[8 + r] * m[14]);
  return o;
}
const apply = (m, p, w = 1) => [0, 1, 2].map((r) => m[r] * p[0] + m[4 + r] * p[1] + m[8 + r] * p[2] + m[12 + r] * w);
const sub = (a, b) => [a[0] - b[0], a[1] - b[1], a[2] - b[2]];
const cross = (a, b) => [a[1] * b[2] - a[2] * b[1], a[2] * b[0] - a[0] * b[2], a[0] * b[1] - a[1] * b[0]];
const dot = (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
const clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));

// ---------- the model file ----------
export function parse(buf) {
  const dv = new DataView(buf);
  if (new TextDecoder().decode(new Uint8Array(buf, 0, 4)) !== "MZR1") throw new Error("not a robot file");
  const hlen = dv.getUint32(4, true);
  const head = JSON.parse(new TextDecoder().decode(new Uint8Array(buf, 8, hlen)).replace(/\0+$/, ""));
  let at = 8 + hlen;
  const take = (Type, n) => { const a = new Type(buf, at, n); at += Math.ceil((n * Type.BYTES_PER_ELEMENT) / 4) * 4; return a; };
  const { centre, scale } = head.quant;
  for (const p of head.parts) {
    if (p.plate) p.spin = 0; // Keep the authored arrangement in the still.
    p.pos = take(Int16Array, p.verts * 3);
    p.nor = take(Int8Array, p.verts * 3);
    p.col = take(Uint8Array, p.verts * 4);
    p.idx = take(Uint16Array, p.tris * 3);
    p.world = new Float32Array(p.verts * 3); // the rest pose, for picking
    for (let i = 0; i < p.verts * 3; i++) p.world[i] = centre[i % 3] + (p.pos[i] / 32767) * scale;
  }
  return head;
}

// ---------- the joints: springs with limits ----------
// Each joint turns about its pivot by roll (about the world's y, which faces the camera: a sideways tip), pitch (about x)
// and yaw (about z). k is stiffness, c damping, max the clamp in radians. A plate also slides on its stick, as far as
// SLIDE and no further.
const DEG = Math.PI / 180;
// Damping is about half of critical for the body (one soft overshoot, then still), less for what dangles: the plates
// wobble a few times and the antenna boings.
export const JOINTS = {
  root: { k: 16, c: 5.2, max: 9 * DEG, inertia: 3.2 },
  kick: { k: 40, c: 6.5, max: 14 * DEG, inertia: 1.2 },
  body: { k: 30, c: 5.8, max: 12 * DEG, inertia: 2.0 },
  arm_l: { k: 38, c: 6.0, max: 20 * DEG, inertia: 0.9 },
  arm_r: { k: 38, c: 6.0, max: 20 * DEG, inertia: 0.9 },
  head: { k: 34, c: 6.4, max: 18 * DEG, inertia: 0.8 },
  antenna: { k: 70, c: 2.6, max: 24 * DEG, inertia: 0.25 },
  plate: { k: 22, c: 2.4, max: 22 * DEG, inertia: 0.35 },
};
export const SLIDE = 0.09; // world units: a plate's centre stays this close to its stick's top, so it never comes off

export function joint(kind) {
  return { kind, j: JOINTS[kind], a: [0, 0, 0], v: [0, 0, 0], goal: [0, 0, 0], s: [0, 0], sv: [0, 0] };
}

const finite = (xs) => xs.every(Number.isFinite);

// One step of a joint's springs. Past SOFT of its limit a joint meets a stiffening cushion, as a real joint does, so
// a hard push slows to a stop rather than hitting a wall; the limit itself is still never passed. A joint that has gone
// non-finite (NaN compares false against every limit) starts again from rest rather than drawing nothing.
export const SOFT = 0.7;
export function step(J, dt) {
  const { k, c, max } = J.j;
  if (!finite(J.a) || !finite(J.v)) { J.a = [0, 0, 0]; J.v = [0, 0, 0]; }
  const edge = SOFT * max;
  for (let i = 0; i < 3; i++) {
    const a = J.a[i], over = Math.abs(a) - edge;
    // The cushion: stiffer the deeper in, and soaking up the push as it goes (damped hardest the deeper in, and only
    // while moving outwards), so a joint never rings back off its limit.
    const deep = over > 0 ? over / (max - edge) : 0, out = J.v[i] * a > 0;
    const cushion = deep ? -Math.sign(a) * deep * deep * k * 6 - (out ? 8 : 2) * Math.sqrt(k) * deep * J.v[i] : 0;
    J.v[i] += (-k * (a - J.goal[i]) - c * J.v[i] + cushion) * dt;
    J.a[i] += J.v[i] * dt;
    if (Math.abs(J.a[i]) > max) { // the hard limit: never past it, and the push spent
      J.a[i] = Math.sign(J.a[i]) * max;
      if (J.v[i] * J.a[i] > 0) J.v[i] *= -0.15;
    }
  }
}

// How many even steps a frame of dt seconds takes: none longer than 1/240 s, so the springs move the same at 30, 60
// or 144 frames a second.
export const substeps = (dt) => Math.max(1, Math.ceil(dt * 240 - 1e-9));
// Smooth noise in [-1, 1]: three incommensurate waves, so the sway never repeats and never jerks.
export const drift = (t, seed) => (Math.sin(t * 0.83 + seed) * 0.5 + Math.sin(t * 1.37 + seed * 2.1) * 0.3 + Math.sin(t * 2.29 + seed * 3.7) * 0.2);
// 0 to 1 and back over d seconds: a blink's lid.
export const blink = (x, d = 0.17) => (x <= 0 || x >= d ? 0 : Math.sin((x / d) * Math.PI) ** 2);
// Eased 0 to 1 over d seconds: how much of the idle life is on, so the first frame is the picture's pose exactly.
export const easeIn = (t, d) => { const x = clamp(t / d, 0, 1); return x * x * (3 - 2 * x); };

const POSTER_FADE = 0.4; // seconds, matching .stage canvas in site.css
export const plateSpeed = (t) => SPIN * easeIn(t - POSTER_FADE, 0.5);

// One step of a plate's slide on its stick: downhill when tilted, a spring back to the stick, and never further than
// SLIDE from it, so the stick's top always stays under the plate.
export function slide(J, dt) {
  if (!finite(J.s) || !finite(J.sv)) { J.s = [0, 0]; J.sv = [0, 0]; }
  for (let i = 0; i < 2; i++) {
    J.sv[i] += (Math.sin(J.a[i === 0 ? 0 : 1]) * (i === 0 ? 2.4 : -2.4) - 26 * J.s[i] - 3.2 * J.sv[i]) * dt;
    J.s[i] += J.sv[i] * dt;
  }
  const l = Math.hypot(J.s[0], J.s[1]);
  if (l > SLIDE) { J.s[0] *= SLIDE / l; J.s[1] *= SLIDE / l; J.sv[0] *= -0.3; J.sv[1] *= -0.3; }
}

// ---------- start and stop ----------
// The page loads this module only when motion is welcome; it stops when the reader turns reduced motion on, and starts
// again when they turn it off.
let stop = null, booting = false, modelBuf = null;
if (stage && img) {
  // A direct link to a section below the hero should never start WebGL.
  const seen = new IntersectionObserver(([entry]) => {
    inView = entry.isIntersecting;
    start();
  });
  function start() {
    if (document.readyState !== "complete" || !canStart()) return;
    if (window.requestIdleCallback) window.requestIdleCallback(boot, { timeout: 2500 });
    else setTimeout(boot, 200);
  }
  seen.observe(stage);
  addEventListener("load", start, { once: true });
  document.addEventListener("visibilitychange", start);
  reduce.addEventListener("change", () => {
    if (reduce.matches) stop?.();
    else start();
  });
}

let inView = false;
function canStart() {
  return inView && !document.hidden && !stop && !booting && !reduce.matches;
}

async function boot() {
  if (!canStart()) return;
  booting = true;
  try {
    const canvas = document.createElement("canvas");
    canvas.setAttribute("aria-hidden", "true");
    const gl = canvas.getContext("webgl", { antialias: true, alpha: true, premultipliedAlpha: true, powerPreference: "low-power" });
    if (!gl) return; // the picture stays
    let model;
    try {
      if (!modelBuf) {
        const res = await fetch("/3d/robot.bin");
        if (!res.ok) return;
        modelBuf = await res.arrayBuffer();
      }
      model = parse(modelBuf.slice(0));
    } catch {
      return;
    }
    if (reduce.matches || !inView || document.hidden) return;
    stage.append(canvas);
    try {
      stop = run(gl, canvas, model);
    } catch {
      canvas.remove(); // the picture stays
    }
  } finally {
    booting = false;
  }
}

function shader(gl, type, src) {
  const s = gl.createShader(type);
  gl.shaderSource(s, src);
  gl.compileShader(s);
  if (!gl.getShaderParameter(s, gl.COMPILE_STATUS)) throw new Error(gl.getShaderInfoLog(s));
  return s;
}
function program(gl, vs, fs) {
  const p = gl.createProgram();
  gl.attachShader(p, shader(gl, gl.VERTEX_SHADER, vs));
  gl.attachShader(p, shader(gl, gl.FRAGMENT_SHADER, fs));
  gl.linkProgram(p);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw new Error(gl.getProgramInfoLog(p));
  return p;
}

// Lit like the family's marks (the Mezze olive, the Potluck tiffin): matte, one smooth warm gradient per form, dark on
// the side away from the sun and bright towards it, and a fine dark speckle on the shade side that thins out by the
// middle. The speckle is fixed to the model (vo, its rest position) so it turns with a plate instead of swimming over
// it; SPK is a dot's cell in world units and PX a device pixel in world units, for the dots' soft edge.
const VS = `attribute vec3 p; attribute vec3 n; attribute vec4 c;
uniform mat4 M, VP; uniform vec3 C; uniform float S;
varying vec3 vn; varying vec4 vc; varying float vz; varying vec3 vo;
void main(){ vec3 r = C + p * S; vec4 w = M * vec4(r, 1.0); vn = mat3(M) * n; vc = c; vz = w.z; vo = r; gl_Position = VP * w; }`;
const MATTE = `#ifdef GL_FRAGMENT_PRECISION_HIGH
precision highp float;
#else
precision mediump float;
#endif
varying vec3 vn; varying vec4 vc; varying vec3 vo;
uniform vec3 L, F, V; uniform float SPK, PX;
vec3 lin(vec3 c){ return pow(c, vec3(2.2)); }
float hash(vec3 p){ p = fract(p * vec3(0.1031, 0.1030, 0.0973)); p += dot(p, p.yxz + 33.33); return fract((p.x + p.y) * p.z); }
float speck(float dens){
  vec3 q = vo / SPK, c = floor(q), f = q - c;
  float h = hash(c);
  if (hash(c + 71.0) > dens) return 0.0;
  vec3 at = 0.3 + 0.4 * vec3(h, hash(c + 17.0), hash(c + 41.0));
  float r = mix(0.16, 0.3, fract(h * 7.31)), aa = PX / SPK * 0.75;
  return 1.0 - smoothstep(r - aa, r + aa, length(f - at));
}
// t: 0 in full shade, 1 full in the sun.
float side(vec3 N){ return smoothstep(-0.4, 0.95, dot(N, L) * 0.82 + dot(N, F) * 0.18); }
vec3 matte(vec3 base, vec3 N, float t, float rough){
  vec3 dark = base * vec3(0.36, 0.3, 0.3) + vec3(0.012, 0.006, 0.004);
  vec3 lite = min(base * vec3(1.3, 1.24, 1.1) + sqrt(base) * vec3(0.05, 0.035, 0.012), vec3(1.0));
  vec3 col = t < 0.5 ? mix(dark, base, smoothstep(0.0, 0.5, t)) : mix(base, lite, smoothstep(0.5, 1.0, t));
  // The olive's crescent: one crisp, lighter shape towards the sun on the small round forms, never a white gloss.
  float hl = rough < 0.3 ? smoothstep(0.86, 0.885, dot(N, normalize(L + V * 0.6))) : 0.0;
  col = mix(col, min(lite * 1.12 + 0.03, vec3(1.0)), hl * 0.75);
  float s = speck(1.0 - smoothstep(0.08, 0.5, t));
  return mix(col, dark * 0.55, s * 0.6);
}`;
// The props' light (build/mezze-props.mjs draws the lower page's props with it, and scenes.js its turning plates).
export const FS = MATTE + `
void main(){
  vec3 base = lin(vc.rgb);
  if (vc.a > 0.995) { gl_FragColor = vec4(pow(min(base * 0.55 + 0.55, 1.0), vec3(1.0 / 2.2)), 1.0); return; }
  float rough = vc.a * 255.0 / 200.0;
  vec3 N = normalize(vn);
  gl_FragColor = vec4(pow(clamp(matte(base, N, side(N), rough), 0.0, 1.0), vec3(1.0 / 2.2)), 1.0);
}`;
// The robot's own finish on the same light: a touch of shade near the ground, and G, a glow each part can turn up
// (the chest light's slow pulse, the eyes when startled). The props keep FS.
const RFS = MATTE + `
varying float vz; uniform float G;
void main(){
  vec3 base = lin(vc.rgb);
  if (vc.a > 0.995) { gl_FragColor = vec4(pow(min(base * (1.25 + G * 2.0) + 0.06 + G * 0.2, 1.0), vec3(1.0 / 2.2)), 1.0); return; }
  float rough = vc.a * 255.0 / 200.0;
  vec3 N = normalize(vn);
  float t = side(N) * mix(0.8, 1.0, smoothstep(0.0, 0.9, vz));
  gl_FragColor = vec4(pow(clamp(matte(base, N, t, rough), 0.0, 1.0), vec3(1.0 / 2.2)), 1.0);
}`;
// The robot's speckle cell in world units: its dots about as big on screen as the lower page's (SPECK in plates.js).
export const ROBOT_SPECK = 0.05;
// Soft shadows on the ground: an ellipse each, under the foot, the cazuela and the napkin.
const SVS = `attribute vec2 q; uniform mat4 VP; uniform vec4 E; varying vec2 u;
void main(){ u = q; gl_Position = VP * vec4(E.xy + q * E.zw, 0.0, 1.0); }`;
const SFS = `precision mediump float; varying vec2 u; uniform float A;
void main(){ float a = A * (1.0 - smoothstep(0.15, 1.0, length(u))); gl_FragColor = vec4(vec3(0.36, 0.29, 0.16) * a, a); }`;

// Draws and animates until the returned function is called, which takes everything down again.
function run(gl, canvas, model) {
  const bye = new AbortController(), on = { signal: bye.signal };
  const prog = program(gl, VS, RFS), sprog = program(gl, SVS, SFS);
  const loc = (p, n) => gl.getUniformLocation(p, n);
  const attr = { p: gl.getAttribLocation(prog, "p"), n: gl.getAttribLocation(prog, "n"), c: gl.getAttribLocation(prog, "c") };
  const parts = model.parts;
  const byName = Object.fromEntries(parts.map((p) => [p.name, p]));
  for (const p of parts) {
    const buf = (data, target = gl.ARRAY_BUFFER) => { const b = gl.createBuffer(); gl.bindBuffer(target, b); gl.bufferData(target, data, gl.STATIC_DRAW); return b; };
    p.gl = { pos: buf(p.pos), nor: buf(p.nor), col: buf(p.col), idx: buf(p.idx, gl.ELEMENT_ARRAY_BUFFER) };
    p.joint = p.name.startsWith("plate:") ? joint("plate") : JOINTS[p.name] ? joint(p.name) : null;
  }
  const quad = gl.createBuffer();
  gl.bindBuffer(gl.ARRAY_BUFFER, quad);
  gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 1, -1, -1, 1, 1, 1]), gl.STATIC_DRAW);

  // The picture's camera: orthographic, looking down at 18 degrees.
  const view = new Float32Array(model.camera.view);
  const invView = rigidInverse(view);
  const [W0, H0] = model.size, aspect = W0 / H0, half = model.camera.ortho / 2;
  const NEAR = 5, FAR = 40;
  // An orthographic projection of the window x0..x1, y0..y1 (camera units). VP0 is the picture's own window, which
  // the labels are placed in; the canvas overhangs the picture (site.css) so a tipped plate is never cut off, and
  // VP is the canvas's wider window, set in resize().
  const ortho = (x0, x1, y0, y1) => new Float32Array([2 / (x1 - x0), 0, 0, 0, 0, 2 / (y1 - y0), 0, 0, 0, 0, -2 / (FAR - NEAR), 0,
    -(x1 + x0) / (x1 - x0), -(y1 + y0) / (y1 - y0), -(FAR + NEAR) / (FAR - NEAR), 1]);
  const VP0 = mul(ortho(-half * aspect, half * aspect, -half, half), view);
  let VP = VP0, win = [-half * aspect, half * aspect, -half, half];
  const camFwd = apply(invView, [0, 0, -1], 0), camRight = apply(invView, [1, 0, 0], 0), camUp = apply(invView, [0, 1, 0], 0);
  const lights = model.lights;
  const toCam = camFwd.map((x) => -x);

  // The face: its eyes glance across the screen (look, in world units along its right and up) and squash along its up
  // to blink (lid: 0 open, 1 shut) or grow when startled (wide).
  const face = { look: [0, 0], lookV: [0, 0], lookGoal: [0, 0], lid: 0, wide: 0, wideV: 0 };
  function eyeMatrix(p) {
    const { up, right } = p.face, s = (1 - 0.92 * face.lid) * (1 + 0.22 * face.wide), w = 1 + 0.12 * face.wide;
    // Scale by s along up and w across it, about the eyes' centre, then slide along the screen.
    const S = I();
    for (let c = 0; c < 3; c++) for (let r = 0; r < 3; r++) S[c * 4 + r] = (r === c ? w : 0) + (s - w) * up[r] * up[c];
    const g = [0, 1, 2].map((i) => right[i] * face.look[0] + up[i] * face.look[1]);
    return mul(T(g[0], g[1], g[2]), about(p.pivot, S));
  }
  // Each part's matrix: its parent's, then its own turn about its pivot (a plate: tilt, slide, spin; the eyes: blink
  // and glance).
  function matrices(t) {
    for (const p of parts) {
      let m = p.parent ? byName[p.parent].m : I();
      const J = p.joint;
      if (J) {
        const r = mul(R(0, 0, 1, J.a[2]), mul(R(0, 1, 0, J.a[0]), R(1, 0, 0, J.a[1])));
        m = mul(m, about(p.pivot, r));
      }
      if (p.face) m = mul(m, eyeMatrix(p));
      if (p.plate) {
        const { centre, axis } = p.plate;
        // Slide in the plate's own plane: two directions across its axis.
        const u = cross(axis, [0, 0, 1]), ul = Math.hypot(...u) || 1, uu = u.map((x) => x / ul), vv = cross(axis, uu);
        m = mul(m, T(uu[0] * J.s[0] + vv[0] * J.s[1], uu[1] * J.s[0] + vv[1] * J.s[1], uu[2] * J.s[0] + vv[2] * J.s[1]));
        m = mul(m, about(centre, R(axis[0], axis[1], axis[2], p.spin)));
      }
      p.m = m;
    }
  }

  // ---------- the pointer: where it touches, and how fast it moves ----------
  // Events come to the figure (the picture's box), not the canvas, which overhangs it and lets clicks through.
  const ptr = { x: 0, y: 0, in: false, vx: 0, vy: 0, t: 0, near: false };
  const rect = () => canvas.getBoundingClientRect();
  function ray(clientX, clientY) {
    const b = rect();
    const fx = (clientX - b.left) / b.width, fy = (clientY - b.top) / b.height;
    return { o: apply(invView, [win[0] + fx * (win[1] - win[0]), win[3] - fy * (win[3] - win[2]), 0]), d: camFwd };
  }
  // The nearest triangle under the ray, in each part's rest pose (the ray is taken into it), or null.
  function pick(r) {
    let best = null;
    for (const p of parts) {
      if (p.name === "ground" || p.face) continue; // the eyes squash, so are not rigid: the screen behind them is the head
      const inv = rigidInverse(p.m);
      const o = apply(inv, r.o), d = apply(inv, r.d, 0);
      const bc = p.bound, oc = sub(o, bc), along = dot(oc, d);
      if (dot(oc, oc) - along * along > bc[3] * bc[3]) continue;
      const w = p.world, ix = p.idx;
      for (let i = 0; i < ix.length; i += 3) {
        const a = ix[i] * 3, b = ix[i + 1] * 3, c = ix[i + 2] * 3;
        const e1 = [w[b] - w[a], w[b + 1] - w[a + 1], w[b + 2] - w[a + 2]], e2 = [w[c] - w[a], w[c + 1] - w[a + 1], w[c + 2] - w[a + 2]];
        const pv = cross(d, e2), det = dot(e1, pv);
        if (Math.abs(det) < 1e-9) continue;
        const tv = [o[0] - w[a], o[1] - w[a + 1], o[2] - w[a + 2]];
        const uu = dot(tv, pv) / det;
        if (uu < 0 || uu > 1) continue;
        const qv = cross(tv, e1), vv = dot(d, qv) / det;
        if (vv < 0 || uu + vv > 1) continue;
        const t = dot(e2, qv) / det;
        if (t > 0 && (!best || t < best.t)) best = { t, part: p, at: apply(p.m, [o[0] + d[0] * t, o[1] + d[1] * t, o[2] + d[2] * t]) };
      }
    }
    return best;
  }

  // A push at world point `at` with velocity `vel` (world units a second, across the screen): a turn for the part it
  // touched about its pivot, and a share for the parts above it. An arm pushed tips the robot that way and its body
  // leans back the other way to keep its balance; a plate pushed wobbles, and the other plates feel it a little.
  const PUSH = 0.055, MAX_KICK = 3.5;
  function push(hit, vel) {
    const kick = (p, share) => {
      const J = p.joint;
      if (!J) return;
      const piv = apply(p.parent ? byName[p.parent].m : I(), p.pivot);
      const tq = cross(sub(hit.at, piv), vel);
      const g = (PUSH * share) / J.j.inertia;
      J.v[0] = clamp(J.v[0] + tq[1] * g, -MAX_KICK, MAX_KICK);
      J.v[1] = clamp(J.v[1] + tq[0] * g, -MAX_KICK, MAX_KICK);
      if (p.name === "head") J.v[2] = clamp(J.v[2] + tq[2] * g, -MAX_KICK, MAX_KICK);
      if (p.plate) { J.sv[0] += dot(vel, camRight) * 0.02 * share; J.sv[1] += dot(vel, camUp) * 0.02 * share; }
    };
    let p = hit.part.name.startsWith("stick:") ? byName[hit.part.parent] : hit.part;
    kick(p, 1);
    // A hard push startles it: the eyes go wide, and the antenna takes the jolt.
    const hard = Math.hypot(...vel);
    face.wideV += clamp(hard * 0.06, 0, 4);
    if (byName.antenna) { const A = byName.antenna.joint; A.v[0] = clamp(A.v[0] - vel[0] * 0.04, -MAX_KICK, MAX_KICK); A.v[1] = clamp(A.v[1] + vel[2] * 0.03, -MAX_KICK, MAX_KICK); }
    const touched = p;
    for (let share = 0.25; p.parent; share *= 0.6) { p = byName[p.parent]; kick(p, share); }
    if (touched.name === "arm_l" || touched.name === "arm_r" || touched.name === "kick") {
      // The balance reflex: the body leans against the tip.
      const B = byName.body.joint, side = Math.sign(byName.root.joint.v[0] || 1);
      B.v[0] = clamp(B.v[0] - side * 0.5 * Math.abs(byName.root.joint.v[0]), -MAX_KICK, MAX_KICK);
    }
    for (const q of parts) if (q.plate && q !== touched) { q.joint.v[0] += (Math.random() - 0.5) * 0.4 * Math.hypot(...vel) * 0.05; q.joint.v[1] += (Math.random() - 0.5) * 0.4 * Math.hypot(...vel) * 0.05; }
  }

  const toWorldVel = (vx, vy) => {
    const b = rect(), k = (win[3] - win[2]) / b.height; // world units per CSS pixel
    return [0, 1, 2].map((i) => camRight[i] * vx * k - camUp[i] * vy * k);
  };
  stage.addEventListener("pointermove", (e) => {
    if (e.target.closest("a")) return;
    const now = e.timeStamp / 1000, dt = Math.max(1 / 240, now - (ptr.t || now - 1 / 60));
    const vx = (e.clientX - ptr.x) / dt, vy = (e.clientY - ptr.y) / dt;
    if (ptr.in) { ptr.vx = ptr.vx * 0.5 + vx * 0.5; ptr.vy = ptr.vy * 0.5 + vy * 0.5; }
    ptr.x = e.clientX; ptr.y = e.clientY; ptr.t = now; ptr.in = true;
    if (e.pointerType !== "mouse" || !stage.classList.contains("live")) return; // touch: the tap is the contact (pointerdown)
    const hit = pick(ray(e.clientX, e.clientY));
    if (hit) {
      // A brush: a push for the distance moved since the last event, in the direction moved.
      const vel = toWorldVel(ptr.vx, ptr.vy);
      const speed = Math.hypot(...vel);
      if (speed > 0.2) push(hit, vel.map((x) => (x * Math.min(dt, 0.05)) / 0.016 / Math.max(1, speed / 25)));
    }
  }, on);
  stage.addEventListener("pointerleave", () => { ptr.in = false; ptr.vx = ptr.vy = 0; }, on);
  stage.addEventListener("pointerdown", (e) => {
    if (e.target.closest("a")) return;
    ptr.x = e.clientX; ptr.y = e.clientY; ptr.t = e.timeStamp / 1000; ptr.in = e.pointerType === "mouse";
    if (!stage.classList.contains("live")) return;
    const hit = pick(ray(e.clientX, e.clientY));
    if (!hit) return;
    // A tap or a click: a push away from the part's middle, as a finger would give it.
    const p = hit.part, centre = apply(p.m, p.bound);
    const away = sub(hit.at, centre);
    const across = [0, 1, 2].map((i) => camRight[i] * dot(away, camRight) + camUp[i] * dot(away, camUp));
    const l = Math.hypot(...across) || 1;
    push(hit, across.map((x) => (x / l) * 45));
  }, on);
  // Near the picture, the head turns to look at the pointer: where it is, worked out here so the frame reads no layout.
  function lookAt(e) {
    const b = rect(), m = 160;
    ptr.near = e.pointerType === "mouse" && e.clientX > b.left - m && e.clientX < b.right + m && e.clientY > b.top - m && e.clientY < b.bottom + m;
    ptr.hx = ((e.clientX - b.left) / b.width - 0.55) * 2;
    ptr.hy = ((e.clientY - b.top) / b.height - 0.3) * 2;
  }
  addEventListener("pointermove", lookAt, { passive: true, signal: bye.signal });

  // ---------- the labels follow their plates ----------
  const tags = [...stage.querySelectorAll(".tags li[data-part]")];
  const project = (pt) => { const c = apply(VP0, pt); return [(c[0] + 1) / 2, (1 - c[1]) / 2]; };
  matrices(0);
  // Each label keeps its place in the page (left and top, as in the picture) and moves by a transform: as far as its
  // part has moved from the picture's pose. Transforms need no layout, so a frame never forces one.
  for (const tag of tags) {
    const p = byName[tag.dataset.part];
    tag.rest = project(p.plate ? p.plate.centre : p.bound);
  }

  // ---------- drawing ----------
  const U = Object.fromEntries(["M", "VP", "C", "S", "L", "F", "V", "SPK", "PX", "G"].map((n) => [n, loc(prog, n)]));
  const SU = { VP: loc(sprog, "VP"), E: loc(sprog, "E"), A: loc(sprog, "A") };
  const sq = gl.getAttribLocation(sprog, "q");
  // The canvas's window and size, measured only when the figure changes size (a ResizeObserver), never in a frame.
  const size = { picW: 1, picH: 1 };
  // If most frames over a full second miss even 30 Hz, draw at CSS
  // resolution. A single long frame or a background tab should not count.
  let pixelRatioLimit = 2, slowFrames = 0, frames = 0, sampleStart = 0;
  function measure() {
    const b = rect(), pic = img.getBoundingClientRect(), dpr = Math.min(devicePixelRatio || 1, pixelRatioLimit);
    if (!pic.width || !pic.height) return;
    const ux = (2 * half * aspect) / pic.width, uy = (2 * half) / pic.height; // camera units per CSS pixel
    win = [-half * aspect - (pic.left - b.left) * ux, half * aspect + (b.right - pic.right) * ux, -half - (b.bottom - pic.bottom) * uy, half + (pic.top - b.top) * uy];
    VP = mul(ortho(...win), view);
    size.picW = pic.width; size.picH = pic.height;
    const w = Math.round(b.width * dpr), h = Math.round(b.height * dpr);
    if (canvas.width !== w || canvas.height !== h) { canvas.width = w; canvas.height = h; }
    gl.viewport(0, 0, canvas.width, canvas.height);
  }
  measure();
  const sizes = new ResizeObserver(measure);
  sizes.observe(stage);
  function draw() {
    gl.clearColor(0, 0, 0, 0);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
    gl.disable(gl.DEPTH_TEST);
    gl.enable(gl.BLEND);
    gl.blendFunc(gl.ONE, gl.ONE_MINUS_SRC_ALPHA);
    gl.useProgram(sprog);
    gl.uniformMatrix4fv(SU.VP, false, VP);
    gl.bindBuffer(gl.ARRAY_BUFFER, quad);
    gl.enableVertexAttribArray(sq);
    gl.vertexAttribPointer(sq, 2, gl.FLOAT, false, 0, 0);
    for (const s of model.shadows) {
      // A shadow that follows a part slides with it, and fades a little as it leans away.
      let [x, y] = s.at, a = s.a;
      const f = s.follow && byName[s.follow];
      if (f) {
        const top = apply(f.m, [x, y, 1.4]);
        x += (top[0] - x) * 0.6; y += (top[1] - y) * 0.6;
        a *= 1 - Math.min(0.3, Math.hypot(top[0] - s.at[0], top[1] - s.at[1]) * 0.8);
      }
      gl.uniform4f(SU.E, x, y, s.r[0], s.r[1]);
      gl.uniform1f(SU.A, a);
      gl.drawArrays(gl.TRIANGLE_STRIP, 0, 4);
    }
    gl.disableVertexAttribArray(sq);
    gl.disable(gl.BLEND);
    gl.enable(gl.DEPTH_TEST);
    gl.useProgram(prog);
    gl.uniformMatrix4fv(U.VP, false, VP);
    gl.uniform3fv(U.C, model.quant.centre);
    gl.uniform1f(U.S, model.quant.scale);
    gl.uniform3fv(U.L, lights.sun);
    gl.uniform3fv(U.F, lights.fill);
    gl.uniform3fv(U.V, toCam);
    gl.uniform1f(U.SPK, ROBOT_SPECK);
    gl.uniform1f(U.PX, (win[3] - win[2]) / canvas.height);
    for (const k of Object.values(attr)) gl.enableVertexAttribArray(k);
    for (const p of parts) {
      gl.uniformMatrix4fv(U.M, false, p.m);
      gl.uniform1f(U.G, p.face ? 0.25 * face.wide + glow.eyes : p.name === "body" ? glow.chest : 0);
      gl.bindBuffer(gl.ARRAY_BUFFER, p.gl.pos); gl.vertexAttribPointer(attr.p, 3, gl.SHORT, true, 0, 0);
      gl.bindBuffer(gl.ARRAY_BUFFER, p.gl.nor); gl.vertexAttribPointer(attr.n, 3, gl.BYTE, true, 0, 0);
      gl.bindBuffer(gl.ARRAY_BUFFER, p.gl.col); gl.vertexAttribPointer(attr.c, 4, gl.UNSIGNED_BYTE, true, 0, 0);
      gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, p.gl.idx);
      gl.drawElements(gl.TRIANGLES, p.idx.length, gl.UNSIGNED_SHORT, 0);
    }
    for (const tag of tags) {
      if (tag.matches(":hover, :focus-within")) continue;
      const p = byName[tag.dataset.part];
      const at = project(apply(p.m, p.plate ? p.plate.centre : p.bound));
      const dx = (at[0] - tag.rest[0]) * size.picW, dy = (at[1] - tag.rest[1]) * size.picH;
      tag.style.transform = `translate(calc(-50% + ${dx.toFixed(1)}px), ${dy.toFixed(1)}px)`;
    }
  }

  // ---------- the loop ----------
  let t = 0, last = 0, raf = 0, shown = false, visible = true;
  // The idle life's clocks: when to blink next, when to glance next, where the weight is going.
  const rnd = (a, b) => a + Math.random() * (b - a);
  const life = { blinkAt: rnd(1.2, 2.5), blinkAgain: 0, glanceAt: rnd(1.5, 3), glance: [0, 0, 0], prevHead: [0, 0, 0] };
  const glow = { chest: 0, eyes: 0 };
  const carriers = parts.filter((p) => p.plate).map((p) => {
    // A plate feels every joint it hangs from, its stick's carrier first.
    const chain = [];
    for (let q = byName[p.parent]; q; q = q.parent ? byName[q.parent] : null) if (q.joint) chain.push(q.joint);
    return [p, chain];
  });
  function idle() {
    const on = easeIn(t - POSTER_FADE, 2.2); // nothing for a moment (the picture fades out), then life fades in
    const root = byName.root.joint, body = byName.body.joint, head = byName.head.joint;
    // Balance: a slow sway on the standing leg, never the same twice, and the body leaning against it.
    root.goal[0] = on * (1.5 * drift(t * 0.9, 1) + 0.35 * Math.sin(t * 2.6)) * DEG;
    root.goal[1] = on * 0.6 * drift(t * 0.7, 4) * DEG;
    // Breath: about every four seconds, the chest rises and the head nods back a hair.
    const breath = Math.sin(t * 1.55);
    body.goal[0] = -0.55 * root.goal[0];
    body.goal[1] = on * 0.9 * breath * DEG;
    // The arms pump a little to keep the plates turning, one after the other, the kicking leg answers.
    byName.arm_l.joint.goal[0] = on * (2.2 * Math.sin(t * 2.1) + 0.8 * drift(t, 7)) * DEG;
    byName.arm_r.joint.goal[0] = on * (2.2 * Math.sin(t * 2.1 + 2.2) + 0.8 * drift(t, 9)) * DEG;
    byName.arm_l.joint.goal[1] = on * 1.2 * Math.sin(t * 2.1 + 1.2) * DEG;
    byName.arm_r.joint.goal[1] = on * 1.2 * Math.sin(t * 2.1 + 3.4) * DEG;
    byName.kick.joint.goal[0] = on * 1.6 * drift(t * 1.2, 3) * DEG;
    // Looking: towards a pointer nearby, eyes first and the head after; else a glance about now and then, held.
    if (ptr.near) {
      life.glance = [clamp(ptr.hx * 0.35, -0.3, 0.3), clamp(ptr.hy * 0.2, -0.2, 0.2), clamp(ptr.hx * 0.05, -0.06, 0.06)];
      life.glanceAt = t + rnd(1, 2);
    } else if (t > life.glanceAt) {
      const centre = Math.random() < 0.4; // often back to the front
      life.glance = centre ? [0, 0, 0] : [rnd(-0.22, 0.22), rnd(-0.1, 0.08), rnd(-0.06, 0.06)];
      life.glanceAt = t + rnd(1.4, 3.6);
      if (Math.random() < 0.5) life.blinkAt = Math.min(life.blinkAt, t + 0.02); // a glance often comes with a blink
    }
    head.goal[2] = on * life.glance[0];
    head.goal[1] = on * life.glance[1] - 0.35 * body.goal[1];
    head.goal[0] = on * (life.glance[2] + 0.6 * DEG * drift(t * 0.6, 5));
    face.lookGoal = [on * clamp(life.glance[0] * 0.45, -0.08, 0.08), on * clamp(-life.glance[1] * 0.4, -0.04, 0.04)];
    // Blinks, every two to six seconds, sometimes twice.
    if (t > life.blinkAt + 0.17) {
      life.blinkAt = life.blinkAgain || t + rnd(2, 6);
      life.blinkAgain = life.blinkAgain ? 0 : Math.random() < 0.2 ? life.blinkAt + 0.24 : 0;
    }
    face.lid = blink(t - life.blinkAt);
    glow.chest = on * 0.12 * (0.5 + 0.5 * Math.sin(t * 1.55 - 0.8));
  }
  function physics(dt) {
    const head = byName.head.joint;
    for (const p of parts) {
      const J = p.joint;
      if (!J) continue;
      step(J, dt);
      if (p.plate) {
        slide(J, dt);
        p.spin += plateSpeed(t) * dt * (1 + Math.abs(J.v[0]) * 0.4);
      }
    }
    // The plates lag behind what carries them: a sway felt through the sticks.
    for (const [p, chain] of carriers) {
      let roll = 0, pitch = 0;
      for (const J of chain) { roll += J.v[0]; pitch += J.v[1]; }
      p.joint.v[0] -= roll * 0.9 * dt;
      p.joint.v[1] -= pitch * 0.5 * dt;
    }
    // The antenna follows the head a beat late: it is pushed by the head's turning, and springs back.
    const A = byName.antenna?.joint;
    if (A) {
      for (let i = 0; i < 2; i++) { A.v[i] -= (head.v[i] - life.prevHead[i]) * 0.9 + (i === 0 ? byName.root.joint.v[0] + byName.body.joint.v[0] : 0) * 1.2 * dt; }
      life.prevHead = [head.v[0], head.v[1], head.v[2]];
    }
    // The eyes: a quick, damped glance (they lead the head), and startled wideness that eases off.
    for (let i = 0; i < 2; i++) {
      face.lookV[i] += (-260 * (face.look[i] - face.lookGoal[i]) - 30 * face.lookV[i]) * dt;
      face.look[i] += face.lookV[i] * dt;
    }
    face.wideV += (-90 * face.wide - 12 * face.wideV) * dt;
    face.wide = clamp(face.wide + face.wideV * dt, -0.3, 1);
    glow.eyes = 0.2 * Math.max(0, face.wide);
  }
  function frame(now) {
    raf = 0;
    if (pixelRatioLimit > 1 && devicePixelRatio > 1) {
      if (!last || !sampleStart) {
        sampleStart = now;
        slowFrames = frames = 0;
      } else {
        frames++;
        if (now - last > 36) slowFrames++;
        if (now - sampleStart >= 1200) {
          if (frames >= 5 && slowFrames > frames * 0.75) {
            pixelRatioLimit = 1;
            measure();
          }
          sampleStart = 0;
        }
      }
    }
    const dt = Math.min(0.05, last ? (now - last) / 1000 : 0);
    last = now;
    t += dt;
    idle();
    for (let i = 0, n = substeps(dt); i < n; i++) physics(dt / n);
    matrices(t);
    draw();
    if (!shown) {
      shown = true;
      stage.classList.add("live");
      stage.title = "Touch the robot";
    }
    if (visible && !document.hidden) raf = requestAnimationFrame(frame);
  }
  let gone = false;
  const go = () => { if (!gone && !raf && visible && !document.hidden) { last = 0; raf = requestAnimationFrame(frame); } };
  const seen = new IntersectionObserver((es) => { visible = es[0].isIntersecting; go(); });
  seen.observe(stage);
  document.addEventListener("visibilitychange", go, on);
  // Take it all down: the picture comes back, and nothing of the robot is left running or held. The picture is back at
  // once under the last frame, which fades out over it (site.css), so a plate that had turned dissolves to the
  // picture's pose instead of jumping to it.
  function teardown() {
    if (gone) return;
    gone = true;
    if (raf) cancelAnimationFrame(raf);
    bye.abort();
    seen.disconnect();
    sizes.disconnect();
    stage.classList.remove("live");
    stage.removeAttribute("title");
    for (const tag of tags) { tag.style.transition = `transform ${POSTER_FADE}s`; tag.style.transform = ""; }
    stop = null;
    setTimeout(() => {
      for (const tag of tags) tag.style.transition = "";
      if (!gl.isContextLost()) {
        for (const p of parts) for (const b of Object.values(p.gl)) gl.deleteBuffer(b);
        gl.deleteBuffer(quad);
        gl.deleteProgram(prog);
        gl.deleteProgram(sprog);
      }
      canvas.remove();
    }, (POSTER_FADE + 0.05) * 1000);
  }
  canvas.addEventListener("webglcontextlost", (e) => { e.preventDefault(); teardown(); }, on);
  go();
  return teardown;
}
