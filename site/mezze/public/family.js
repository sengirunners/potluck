/* The family's motion layer, shared by potluck.sh and mezze.sh (mezze.sh gets a copy from the build). Each site's own
   scripts still run its art; this one runs what the two share, and then the page's own part (window.FamilyPage,
   defined by a deferred script that runs before DOMContentLoaded).
   - Full or light: reduced motion, a screen 760 px or narrower or a touch screen, 4 cores or 4 GB or less,
     Save-Data or a 2G or 3G connection get the light page (no scroll-linked motion, cuts drawn at rest, text only fades). Reduced motion shows everything at once.
   - One rAF loop that runs only while the page scrolls, resizes or something is still settling.
   - Cuts: the section edges are redrawn for the real width and open as they pass, like tiers lifting apart.
   Layout is measured once per resize, never per frame. Without this script every section shows as drawn. */
(function () {
  const root = document.documentElement;
  const mm = (s) => matchMedia(s).matches;
  const conn = navigator.connection || {};
  const still = mm("(prefers-reduced-motion: reduce)");
  // The same test as mezze.sh's motion.js (startStill), so the two sites and Mezze's 3D agree on who gets the light page.
  const light = still || mm("(max-width: 760px), (pointer: coarse)") || navigator.hardwareConcurrency <= 4 ||
    navigator.deviceMemory <= 4 || !!conn.saveData || ["slow-2g", "2g", "3g"].includes(conn.effectiveType);
  root.classList.add(light ? "light" : "full");
  if (still) root.classList.add("still");

  const clamp = (x, a = 0, b = 1) => Math.min(b, Math.max(a, x));
  const lerp = (a, b, t) => a + (b - a) * t;
  const inout = (t) => { t = clamp(t); return t < .5 ? 4 * t * t * t : 1 - Math.pow(-2 * t + 2, 3) / 2; };

  let vw = innerWidth, vh = innerHeight, last = 0, queued = false;
  const frames = [], measures = [];
  function frame(now) {
    queued = false;
    const y = scrollY, dt = Math.min(0.05, last ? (now - last) / 1000 : 1 / 60);
    last = now;
    let again = false;
    for (const f of frames) if (f(y, dt, now)) again = true;
    if (again) kick(); else last = 0;
  }
  function kick() { if (!queued) { queued = true; requestAnimationFrame(frame); } }
  function measure() { vw = innerWidth; vh = innerHeight; for (const m of measures) m(); kick(); }
  addEventListener("scroll", kick, { passive: true });
  let rt = 0;
  addEventListener("resize", () => { clearTimeout(rt); rt = setTimeout(measure, 90); });

  // A value that follows its target softly: k is how quickly, per second. step() is true while it moves.
  function follower(x = 0, k = 8) {
    return { x, t: x, k, step(dt) {
      const d = this.t - this.x;
      if (Math.abs(d) < 0.0005) { if (this.x === this.t) return false; this.x = this.t; return true; }
      this.x += d * (1 - Math.exp(-dt * this.k)); return true;
    } };
  }
  function box(el) {
    const r = el.getBoundingClientRect();
    return { x: r.left + scrollX, y: r.top + scrollY, w: r.width, h: r.height, cx: r.left + scrollX + r.width / 2, cy: r.top + scrollY + r.height / 2 };
  }

  // scrub(el, fn, {a, b, k}): fn(p) as the element's centre rises from a to b (fractions of the viewport height).
  function scrub(el, fn, o = {}) {
    if (light || !el) return;
    let B = null;
    const f = follower(0, o.k || 7);
    // Measured without the transform fn sets, so the element's place is where it rests.
    measures.push(() => { const t = el.style.transform, tr = el.style.transition; el.style.transition = "none"; el.style.transform = ""; B = box(el); el.style.transform = t; el.offsetWidth; el.style.transition = tr; });
    frames.push((y, dt) => {
      if (!B) return false;
      const a = o.a ?? 1, b = o.b ?? 0.45;
      f.t = clamp((a * vh - (B.cy - y)) / ((a - b) * vh));
      const moving = f.step(dt);
      if (f.x !== f.seen) { f.seen = f.x; fn(f.x, B); }
      return moving;
    });
  }

  // The section cuts. When one side is plain paper, that side draws a thin tapered sliver of the other side's colour
  // instead, so the edge reads as a cut (sliver, paper gap, band), as between the tiffin's tiers.
  function cuts() {
    document.querySelectorAll(".fcut").forEach((c) => {
      const svg = c.querySelector("svg"), pa = c.querySelector(".ca"), pb = c.querySelector(".cb");
      if (!svg || !pa || !pb) return;
      const swoosh = c.dataset.shape === "swoosh";
      const H = 120;
      let W = 1440;
      const paperA = /fg-paper/.test(pa.getAttribute("fill")), paperB = /fg-paper/.test(pb.getAttribute("fill"));
      if (paperA && !paperB) pa.setAttribute("fill", pb.getAttribute("fill"));
      if (paperB && !paperA) pb.setAttribute("fill", pa.getAttribute("fill"));
      const draw = (p) => {
        const e = inout(p);
        // The gap tapers like the tiffin's cut: thin at one end, wide at the other.
        const gL = lerp(3, 8, e), gR = lerp(8, 22, e), tL = lerp(1, 2, e), tR = lerp(6, 15, e);
        let A, B;
        if (swoosh) {
          const yL = 46, yR = 54, s = lerp(10, 30, e);
          const c1 = [W * 0.66, yR - s], c2 = [W * 0.34, yL + s], m = (gL + gR) / 2, tm = (tL + tR) / 2;
          const curveA = `C${c1[0]} ${c1[1]} ${c2[0]} ${c2[1]} 0 ${yL}`;
          const curveB = `C${c2[0]} ${c2[1] + m} ${c1[0]} ${c1[1] + m} ${W} ${yR + gR}`;
          A = paperA ? `M${W} ${yR - tR}C${c1[0]} ${c1[1] - tm} ${c2[0]} ${c2[1] - tm} 0 ${yL - tL}V${yL}C${c2[0]} ${c2[1]} ${c1[0]} ${c1[1]} ${W} ${yR}Z` : `M0 0H${W}V${yR}${curveA}Z`;
          B = paperB ? `M0 ${yL + gL}${curveB}V${yR + gR + tR}C${c1[0]} ${c1[1] + m + tm} ${c2[0]} ${c2[1] + m + tm} 0 ${yL + gL + tL}Z` : `M0 ${H}V${yL + gL}${curveB}V${H}Z`;
        } else {
          const yL = 30, yR = 42, sag = lerp(8, 30, e), qy = yL + sag * 2, m = (gL + gR) * 0.55, tm = (tL + tR) / 2;
          A = paperA ? `M${W} ${yR - tR}Q${W / 2} ${qy - tm} 0 ${yL - tL}V${yL}Q${W / 2} ${qy} ${W} ${yR}Z` : `M0 0H${W}V${yR}Q${W / 2} ${qy} 0 ${yL}Z`;
          B = paperB ? `M0 ${yL + gL}Q${W / 2} ${qy + m} ${W} ${yR + gR}V${yR + gR + tR}Q${W / 2} ${qy + m + tm} 0 ${yL + gL + tL}Z` : `M0 ${H}V${yL + gL}Q${W / 2} ${qy + m} ${W} ${yR + gR}V${H}Z`;
        }
        pa.setAttribute("d", A); pb.setAttribute("d", B);
      };
      measures.push(() => { W = Math.max(320, Math.round(c.clientWidth)); svg.setAttribute("viewBox", `0 0 ${W} ${H}`); draw(light ? 0.7 : (c.__p || 0)); });
      scrub(c, (p) => { c.__p = p; draw(p); }, { a: 1.05, b: 0.4, k: 5 });
    });
  }

  // Reveal on scroll: the light page fades; with reduced motion (or no IntersectionObserver) nothing is hidden. Once
  // a part has risen in, its marker comes off, so its own transitions and hover motion are its own again.
  const io = !still && "IntersectionObserver" in window ? new IntersectionObserver((es) => {
    for (const e of es) {
      if (!e.isIntersecting) continue;
      const el = e.target;
      io.unobserve(el);
      el.classList.add("fam-in");
      setTimeout(() => { el.removeAttribute("data-fam-reveal"); el.classList.remove("fam-in"); }, 1500 + 90 * Number(el.style.getPropertyValue("--fam-d") || 0));
    }
  }, { rootMargin: "0px 0px -6% 0px" }) : null;
  function reveal(sel, stagger) {
    if (!io) return;
    document.querySelectorAll(sel).forEach((el, i) => {
      if (el.closest("[data-fam-reveal]")) return;
      el.setAttribute("data-fam-reveal", "");
      if (stagger) el.style.setProperty("--fam-d", String(i % stagger));
      io.observe(el);
    });
  }

  // The pointer, -1..1 across the viewport, followed softly (fine pointers on the full page only).
  const pointer = { x: follower(0, 5), y: follower(0, 5), on: !light && mm("(pointer: fine)") };
  if (pointer.on) {
    addEventListener("pointermove", (e) => { pointer.x.t = (e.clientX / vw) * 2 - 1; pointer.y.t = (e.clientY / vh) * 2 - 1; kick(); }, { passive: true });
    frames.push((y, dt) => pointer.x.step(dt) | pointer.y.step(dt));
  }

  window.Family = { light, still, clamp, lerp, inout, follower, box, scrub, reveal, pointer, kick, measure,
    onFrame: (f) => frames.push(f), onMeasure: (f) => measures.push(f), get vw() { return vw; }, get vh() { return vh; } };

  function boot() {
    cuts();
    if (window.FamilyPage) window.FamilyPage(window.Family);
    requestAnimationFrame(measure);
    if (document.fonts) document.fonts.ready.then(measure);
    addEventListener("load", () => { measure(); setTimeout(measure, 600); }, { once: true });
  }
  // Deferred page scripts (which define FamilyPage) run after this one but before DOMContentLoaded.
  if (document.readyState === "complete") boot(); else document.addEventListener("DOMContentLoaded", boot, { once: true });
})();
