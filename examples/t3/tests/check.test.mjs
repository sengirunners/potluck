import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, writeFileSync, rmSync, mkdirSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { demoCheckout } from "../demo.mjs";
import {
  check,
  receipt,
  settings,
  pin,
  scheduledProvider,
  availableProviders,
} from "../lib/check.mjs";

const sha = "a".repeat(40);
const result = { state: "exited", exit: 0, commit: sha, kept: false, released: true };

test("only a matching, released job has a test result", () => {
  assert.equal(receipt(JSON.stringify(result), sha, 0), 0);
  for (const patch of [
    { state: "lost" },
    { state: "timeout" },
    { state: "interrupted" },
    { commit: "b".repeat(40) },
    { released: false },
    { kept: true },
    { kept: undefined },
    { exit: 1 },
    { exit: undefined },
  ]) {
    assert.throws(() => receipt(JSON.stringify({ ...result, ...patch }), sha, 0));
  }
  assert.throws(() => receipt("not JSON", sha, 0));
});

function fixture(t) {
  const dir = mkdtempSync(join(tmpdir(), "potluck-t3-"));
  const repo = join(dir, "sample project");
  mkdirSync(repo);
  const env = { HOME: dir, GIT_CONFIG_NOSYSTEM: "1", PATH: dir + ":/usr/bin:/bin" };
  for (const [key, value] of Object.entries(env)) {
    const old = process.env[key];
    process.env[key] = value;
    t.after(() => {
      if (old === undefined) delete process.env[key];
      else process.env[key] = old;
    });
  }
  t.after(() => rmSync(dir, { force: true, recursive: true }));
  return {
    ...settings({ POTLUCK_T3_REPO: repo, POTLUCK_T3_STATE: join(dir, "runs") }),
    provider: "potluck",
    commit: sha,
    runId: "example",
  };
}

test("pin resolves the committed checkout before selection", async (t) => {
  const { repo: work } = fixture(t);
  const { repo } = demoCheckout(work);
  const commit = execFileSync("git", ["rev-parse", "HEAD"], { cwd: repo, encoding: "utf8" }).trim();
  assert.equal(await pin(repo), commit);
  assert.equal(await pin(repo, commit), commit);
  await assert.rejects(pin(repo, "b".repeat(40)), /checkout changed/);
  await assert.rejects(pin("relative"));
});

test("nonzero tests are data, the operator selects the script, and a replay can't allocate twice", async (t) => {
  const opts = fixture(t);
  const log = join(process.env.HOME, "args");
  writeFileSync(
    join(process.env.HOME, "potluck"),
    `#!/bin/sh
printf '%s\\n' "$@" >>"$HOME/args"
printf '%05000d\\033[31mfailed\\033[0m' 0 >&2
echo '${JSON.stringify({ ...result, exit: 7 })}'
exit 7
`,
    { mode: 0o700 },
  );
  const [first, second] = await Promise.allSettled([check(opts), check(opts)]);
  const runs = [first, second];
  const report = runs.find((r) => r.status === "fulfilled").value;
  assert.equal(report.status, "Tests failed");
  assert.equal(report.exit, 7);
  assert.equal(report.cleanup, "Sandbox released");
  assert.ok(report.output.endsWith("failed"));
  assert.ok(report.output.length <= 4096);
  assert.match(runs.find((r) => r.status === "rejected").reason.message, /Already attempted/);
  assert.deepEqual(readFileSync(log, "utf8").trim().split("\n"), [
    "status",
    "--json",
    "run",
    "--json",
    "--os",
    "linux",
    "--ref",
    sha,
    "--wait",
    "0",
    "--timeout",
    "2m",
    "--",
    "sh",
    "./ci/test.sh",
  ]);
});

test("bad inputs and pre-cancelled runs cannot launch a job", async (t) => {
  const opts = fixture(t);
  for (const bad of [
    { provider: "shell" },
    { provider: "docker" },
    { provider: "boat" },
    { provider: "sengi" },
    { provider: "sengi", sengiProject: "configured" },
    { script: "../bad" },
    { script: "/tmp/other" },
    { commit: "HEAD" },
    { signal: AbortSignal.abort() },
  ]) {
    await assert.rejects(
      check({ ...opts, ...bad }),
      /Unknown provider|DOCKER_IMAGE|BOAT_KEY_FILE|SENGI_PROJECT|Expected|abort/i,
    );
  }
});

test("only the overlapping pickup fails until the demo fix is committed", async (t) => {
  const { repo: work } = fixture(t);
  const { repo, demoFix } = demoCheckout(work);
  const run = () => spawnSync("sh", ["ci/test.sh"], { cwd: repo, encoding: "utf8" });
  const before = await pin(repo);
  const broken = run();
  assert.equal(broken.status, 1, broken.stderr);
  assert.match(broken.stderr, /test_back_to_back .* ok/);
  assert.match(broken.stderr, /test_other_truck .* ok/);
  assert.match(broken.stderr, /test_overlapping_pickup .* FAIL/);
  assert.match(broken.stderr, /Truck 12 is already on Oak Street/);
  assert.match(broken.stderr, /FAILED \(failures=1\)/);
  demoFix();
  await assert.rejects(pin(repo, before), /checkout changed/);
  const fixed = run();
  assert.equal(fixed.status, 0, fixed.stderr);
  assert.match(fixed.stderr, /Ran 3 tests/);
  assert.match(fixed.stderr, /test_overlapping_pickup .* ok/);
  assert.throws(() => demoCheckout(work), /EEXIST/);
});

test("daily checks default to Potluck and never silently switch providers", () => {
  const env = {
    T3CODE_HOME: "/tmp/example",
    POTLUCK_T3_SENGI_PROJECT: "a-project",
    POTLUCK_T3_SENGI_TOKEN_FILE: "/tmp/example/key",
  };
  assert.equal(scheduledProvider(settings(env)), "potluck");
  const config = settings({ ...env, POTLUCK_T3_DAILY_PROVIDER: "sengi" });
  assert.equal(scheduledProvider(config), "sengi");
  assert.deepEqual(availableProviders(config), ["potluck", "sengi"]);
  assert.throws(
    () => scheduledProvider({ ...config, sengiTokenFile: undefined }),
    /configured Sengi/,
  );
  assert.throws(() => scheduledProvider({ ...config, dailyProvider: "Sengi" }), /configured Sengi/);
});
