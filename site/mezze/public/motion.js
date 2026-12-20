// Shared by the hero and the scenes. The OS preference always wins. A small
// screen or limited resources change the initial choice, not the ability to play.
export function startStill({ small, hardwareConcurrency, deviceMemory, connection }) {
  return small || hardwareConcurrency <= 4 || deviceMemory <= 4 ||
    !!connection?.saveData || ["slow-2g", "2g", "3g"].includes(connection?.effectiveType);
}

export const paused = new EventTarget();
paused.matches = true;

export function setupMotion({ reduced, light, button, load }) {
  let off = light, started = false, failed = false;
  function update() {
    button.hidden = failed || reduced.matches;
    button.textContent = off ? "Play animations" : "Pause animations";
    const still = off || reduced.matches;
    if (paused.matches === still) return;
    paused.matches = still;
    paused.dispatchEvent(new Event("change"));
    if (!still && !started) {
      started = true;
      load().then((available) => {
        if (!available) {
          failed = true;
          button.hidden = true;
        }
      });
    }
  }
  button.addEventListener("click", () => {
    off = !off;
    update();
  });
  reduced.addEventListener("change", update);
  update();
}
