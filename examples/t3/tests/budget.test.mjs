import test from "node:test";
import { strict as assert } from "node:assert";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { execFileSync } from "node:child_process";
import { settings, availableProviders, check, scheduledProvider } from "../lib/check.mjs";
import { choices, remember, fee } from "../lib/usage.mjs";
import { demoCheckout } from "../demo.mjs";

test("owned-only policy constrains prompts, automation and direct requests", async () => {
  const config = settings({
    POTLUCK_T3_OWNED_ONLY: "1",
    POTLUCK_T3_DOCKER_IMAGE: "node:22",
    POTLUCK_T3_BOAT_KEY_FILE: "/key",
    POTLUCK_T3_SENGI_PROJECT: "p",
    POTLUCK_T3_SENGI_TOKEN_FILE: "/token",
    T3CODE_HOME: "/tmp/home",
  });
  assert.deepEqual(availableProviders(config), ["docker"]);
  assert.throws(() => scheduledProvider(config), /configured/);
  for (const provider of ["potluck", "boat", "sengi"])
    await assert.rejects(check({ ...config, provider }), /owned-only/);
  assert.deepEqual(availableProviders({ ...config, owned: true }), ["potluck", "docker"]);
  assert.equal(fee(config, "sengi", 2), "2 metered min · internal");
  assert.equal(fee(config, "potluck"), "Pool rates apply");
  assert.match(fee(config, "boat"), /Paid/);
});

function scratch(t) {
  const root = mkdtempSync(join(tmpdir(), "rolloff-test-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return root;
}

test("recent timings are per checkout, script, commit and image", async (t) => {
  const state = scratch(t);
  const config = { state, repo: state, script: "ci/test.sh", image: "node:22" };
  await remember(config, "docker", "abc", 4.56);
  const label = async (changes = {}, commit = "abc") =>
    (await choices({ ...config, ...changes }, ["docker"], commit))[0].description;
  assert.equal(await label(), "last run 4.6s · 1 run · $0.00 provider fee · Local container");
  for (const change of [{ script: "ci/other.sh" }, { image: "node:24" }, { repo: "/other" }])
    assert.doesNotMatch(await label(change), /last run/);
  assert.doesNotMatch(await label({}, "def"), /last run/);
});

test("dispatch CI runs all regressions and the full synthetic batch against a known digest", (t) => {
  const work = scratch(t);
  const previous = process.env.HOME;
  process.env.HOME = work;
  t.after(() => {
    if (previous === undefined) delete process.env.HOME;
    else process.env.HOME = previous;
  });
  const { repo, demoFix } = demoCheckout(work, { batch: true });
  assert.equal(demoFix, undefined);
  const out = execFileSync("sh", ["ci/test.sh"], {
    cwd: repo,
    encoding: "utf8",
    env: { HOME: work, PATH: process.env.PATH },
    stdio: "pipe",
  });
  assert.match(
    out,
    /PASS \| 10,000 routes optimized \| 80,000 jobs \| 160,000 stops.*sha256=14293fe770868fdb2042a829e84987afa41f74830bc4fbf0d8a362e2c12a952e/,
  );
  assert.match(out, /Batch runtime: [0-9.]+s/);
});

test("history and labels distinguish explicit machine sizes without raising the default", async (t) => {
  const state = scratch(t);
  const cfg = {
    ...settings({
      POTLUCK_T3_BOAT_SIZES: "default,small",
      POTLUCK_T3_SENGI_SIZES: "standard-2,standard-8",
    }),
    state,
    repo: state,
  };
  for (const sec of [64, 44, 53, 48])
    await remember({ ...cfg, size: "default" }, "boat", "abc", sec);
  const list = await choices(cfg, ["boat", "sengi"], "abc");
  assert.deepEqual(
    list.map((o) => o.value),
    ["Boat · 2 vCPU", "Boat · 4 vCPU", "Sengi · 2 vCPU", "Sengi · 8 vCPU"],
  );
  assert.deepEqual(
    list.map((o) => o.timing),
    ["No history", "44.0s–1m 4s · 4 runs", "No history", "No history"],
  );
  assert.match(list[1].description, /Paid/);
  for (const bad of ["default", "small,evil", "small,standard-2"])
    await assert.rejects(choices({ ...cfg, sizes: { boat: bad } }, ["boat"], "abc"), /supported/);
});
