import test from "node:test";
import assert from "node:assert/strict";
import { startStill, setupMotion, paused } from "../mezze/public/motion.js";

test("small screens and constrained devices start with the poster, unknown hints do not block motion", () => {
  for (const hints of [
    { small: true }, { hardwareConcurrency: 4 }, { deviceMemory: 2 },
    { connection: { saveData: true } }, { connection: { effectiveType: "3g" } },
  ]) assert.equal(startStill(hints), true);
  assert.equal(startStill({}), false);
  assert.equal(startStill({ hardwareConcurrency: 8, connection: { effectiveType: "4g" } }), false);
});

test("the light view loads nothing until play, and a user's pause survives OS changes", () => {
  const reduced = new EventTarget(), button = new EventTarget();
  reduced.matches = false;
  let loads = 0;
  setupMotion({ reduced, light: true, button, async load() { loads++; return true; } });
  assert.equal(loads, 0);
  assert.equal(button.hidden, false);
  assert.equal(button.textContent, "Play animations");
  const click = () => button.dispatchEvent(new Event("click"));
  const change = (matches) => {
    reduced.matches = matches;
    reduced.dispatchEvent(new Event("change"));
  };
  click();
  assert.equal(loads, 1);
  assert.equal(paused.matches, false);
  assert.equal(button.textContent, "Pause animations");
  change(true);
  assert.equal(button.hidden, true);
  assert.equal(paused.matches, true);
  change(false);
  assert.equal(paused.matches, false);
  click();
  assert.equal(paused.matches, true);
  change(true);
  change(false);
  assert.equal(paused.matches, true);
  assert.equal(loads, 1);
});

test("a failed animation download leaves the poster without a dead control", async () => {
  const reduced = new EventTarget(), button = new EventTarget();
  reduced.matches = false;
  setupMotion({ reduced, light: false, button, load: async () => false });
  await Promise.resolve();
  assert.equal(button.hidden, true);
});
