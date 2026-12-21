// The family look's motion for mezze.sh (family.js runs it; without it the page shows as drawn): soft reveals, the
// olive's pick as the page's progress line, plates carried from the pass to the next scenes, and the 3D scenes
// settling in and leaning toward the pointer. robot.js, scenes.js, plates.js and motion.js still run every render
// and its animation; on the light page (phones, reduced motion, Save-Data, low memory) only the reveals run.
window.FamilyPage = (F) => {
  const $ = (s) => document.querySelector(s), $$ = (s) => [...document.querySelectorAll(s)];

  F.reveal(".hero .say > *", 8);
  F.reveal(".open > *", 3);
  F.reveal(".beat > div", 0);
  F.reveal(".guests > h2, .guests > .lead, .seat", 3);
  F.reveal(".card-r > *", 4);
  F.reveal(".house > div > *", 4);
  F.reveal(".res > div > *", 4);

  if (F.light) return;

  // The olive's pick becomes the page's progress line: it shows once you leave the hero, and the olive rides its end.
  const rail = $(".pick-rail"), hero = $(".hero");
  if (rail && hero) {
    let heroEnd = 0, docH = 1;
    F.onMeasure(() => { const b = F.box(hero); heroEnd = b.y + b.h * 0.6; docH = document.documentElement.scrollHeight - F.vh; });
    const rp = F.follower(0, 6);
    F.onFrame((y, dt) => {
      rp.t = F.clamp(y / Math.max(1, docH));
      const moving = rp.step(dt);
      rail.style.setProperty("--p", rp.x.toFixed(4));
      rail.classList.toggle("on", y > heroEnd * 0.5);
      return moving;
    });
  }

  // Plates carried from the pass to the scenes that use them, scroll-linked: olives to the mail rail, cheese to the
  // timer. The carrier flies the plate's still; the plates at both ends hide while it flies (a live plate's canvas is
  // inside it, so it hides too), so only one copy ever shows.
  function travel(from, to, arc) {
    if (!from || !to) return;
    const c = document.createElement("div");
    c.className = "plate-carrier";
    c.style.backgroundImage = `url(/img/props/plate-${from.dataset.food}.webp)`;
    document.body.append(c);
    let A = null, B = null;
    const f = F.follower(0, 6);
    F.onMeasure(() => {
      // Measured at rest: without the slide-in offset the scenes below are given while they settle in.
      const arts = [from, to].map((d) => d.closest(".art")).filter(Boolean), saved = arts.map((a) => [a.style.transform, a.style.transition]);
      arts.forEach((a) => { a.style.transition = "none"; a.style.transform = ""; });
      A = F.box(from); B = F.box(to);
      arts.forEach((a, i) => { a.style.transform = saved[i][0]; a.offsetWidth; a.style.transition = saved[i][1]; });
      Object.assign(c.style, { left: `${B.x}px`, top: `${B.y}px`, width: `${B.w}px`, height: `${B.h}px` });
    });
    F.onFrame((y, dt) => {
      if (!A || !B.w) return false;
      const y0 = A.cy - 0.36 * F.vh, y1 = B.cy - 0.62 * F.vh;
      f.t = F.clamp((y - y0) / Math.max(1, y1 - y0));
      const moving = f.step(dt);
      const e = F.inout(f.x), dx = A.cx - B.cx, dy = A.cy - B.cy, len = Math.hypot(dx, dy) || 1;
      const a = arc * Math.sin(Math.PI * e), s = F.lerp(A.w / B.w, 1, e);
      c.style.transform = `translate(${dx * (1 - e) - (dy / len) * a}px,${dy * (1 - e) + (dx / len) * a}px) rotate(${Math.sin(Math.PI * e) * -10}deg) scale(${s})`;
      c.style.visibility = f.x > 0.004 && f.x < 0.996 ? "visible" : "hidden";
      from.style.visibility = f.x > 0.004 ? "hidden" : "";
      to.style.visibility = f.x < 0.996 ? "hidden" : "";
      return moving;
    });
  }
  travel($("[data-beat=pass] .dish[data-food=olives]"), $("[data-beat=mail] .dish.idle[data-food=olives]"), 120);
  travel($("[data-beat=pass] .dish[data-food=cheese]"), $("[data-beat=lease] .dish.lp"), -140);

  // Each 3D scene settles in as it reaches the middle of the screen, from the side its words are not on.
  $$(".beat .art, .house .art").forEach((art) => {
    const side = art.closest(".flip") ? 1 : -1;
    F.scrub(art, (p) => { art.style.transform = `translate3d(${(1 - p) * side * 46}px,${(1 - p) * 34}px,0) scale(${F.lerp(0.95, 1, p)})`; }, { a: 1.1, b: 0.55, k: 6 });
  });

  // The hero picture leans a little toward the pointer and drifts as the page moves (the robot keeps its own physics).
  const stage = $(".hero .stage");
  if (stage && F.pointer.on) {
    let sy = 0;
    F.scrub(stage, (p) => { sy = (p - 0.5) * -40; }, { a: 0.9, b: -0.3, k: 6 });
    F.onFrame(() => { stage.style.transform = `translate3d(${F.pointer.x.x * 8}px,${sy + F.pointer.y.x * 6}px,0)`; return false; });
  }
};
