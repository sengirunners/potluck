import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readdirSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { check } from "../lib/check.mjs";
import { runDocker } from "../lib/docker.mjs";

// Capture the real Git archive with a stand-in for Docker. No daemon required.
function fixture(t) {
  const repo = mkdtempSync(join(tmpdir(), "docker-test-"));
  const env = {
    PATH: repo + ":/usr/bin:/bin",
    HOME: repo,
    GIT_CONFIG_NOSYSTEM: "1",
    DOCKER_CONTEXT: "",
    DOCKER_HOST: "unix://" + join(repo, "no-daemon"),
    MODE: "",
  };
  for (const [key, value] of Object.entries(env)) {
    const original = process.env[key];
    process.env[key] = value;
    t.after(() => {
      if (original === undefined) delete process.env[key];
      else process.env[key] = original;
    });
  }
  t.after(() => rmSync(repo, { recursive: true, force: true }));
  const git = (...args) => execFileSync("git", args, { cwd: repo, encoding: "utf8" }).trim();
  git("init", "-q");
  writeFileSync(join(repo, "version"), "pinned");
  git("add", "version");
  git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture");
  const commit = git("rev-parse", "HEAD");
  writeFileSync(join(repo, "version"), "dirty");
  writeFileSync(
    join(repo, "docker"),
    `#!/bin/sh
set -eu
cd "$HOME"
case "$1" in
  run)
    printf '%s\\n' "$@" > args
    echo "label=$(grep '^potluck.t3.attempt=' args)" > filter
    tar -xOf - version > received
    case "$MODE" in
      cancel) touch live; exec sleep 15 ;;
      during-cleanup) exit 0 ;;
      stuck) touch live ;;
      error) echo unavailable >&2; exit 125 ;;
    esac
    printf '%09000d' 0
    echo end
    exit 7 ;;
  ps)
    grep -qxF -- "$5" filter
    if test "$MODE" = during-cleanup; then
      touch cleaning
      for n in $(seq 1 150); do test -e finish && break; sleep 0.02; done
    fi
    if test -e live; then printf '%064d\\n' 1; fi ;;
  rm)
    test "$2" = -fv && test "$3" = "$(printf '%064d' 1)" || exit 1
    if test "$MODE" != stuck; then rm live; fi ;;
  *) exit 1 ;;
esac
`,
    { mode: 0o700 },
  );
  const controller = new AbortController();
  const run = (mode, overrides) => {
    process.env.MODE = mode;
    return runDocker({
      repo,
      commit,
      script: "ci/test.sh",
      image: "test-image",
      id: "1234567890abcdef12345678",
      signal: controller.signal,
      ...overrides,
    });
  };
  return { repo, commit, run, controller };
}

test("ships the committed snapshot, limits resources and drains long failing output", async (t) => {
  const { repo, run } = fixture(t);
  const { exit, output } = await run("normal");
  assert.equal(exit, 7);
  assert.equal(output, "0".repeat(4092) + "end\n");
  assert.equal(readFileSync(join(repo, "received"), "utf8"), "pinned");
  const args = readFileSync(join(repo, "args"), "utf8").trim().split("\n");
  for (const flag of [
    "--rm",
    "--network=none",
    "--pull=never",
    "--cpus=1",
    "--memory=512m",
    "--pids-limit=128",
    "--read-only",
    "--cap-drop=ALL",
    "--user=65534:65534",
  ]) {
    assert.ok(args.includes(flag), flag);
  }
  assert.equal(args.at(-1), "ci/test.sh");
});

test("rejects missing commits before starting Docker and reports launch failures", async (t) => {
  const { repo, run } = fixture(t);
  await assert.rejects(
    run("normal", { commit: "0".repeat(40) }),
    /git --no-replace-objects archive/,
  );
  assert.ok(!existsSync(join(repo, "args")));
  await assert.rejects(run("error"), /unavailable/);
});

test("cancellation waits for cleanup", async (t) => {
  const { repo, run, controller } = fixture(t);
  const cancelled = assert.rejects(run("cancel"), { name: "AbortError" });
  const live = join(repo, "live");
  for (let i = 0; i < 200 && !existsSync(live); i++) await delay(10);
  const started = existsSync(live);
  controller.abort();
  await cancelled;
  assert.ok(started);
  assert.ok(!existsSync(live));
});

test("a cancelled T3 run stops an active provider even with an uninterrupted step", async (t) => {
  const { repo, commit, controller } = fixture(t);
  process.env.MODE = "cancel";
  const live = join(repo, "live");
  const state = join(repo, "attempts");
  let observed = false;
  const config = {
    repo,
    commit,
    state,
    provider: "docker",
    image: "test-image",
    script: "ci/test.sh",
    runId: "running",
    signal: controller.signal,
    isRunning: async () => {
      observed ||= existsSync(live);
      return !observed;
    },
  };
  await assert.rejects(check(config), { name: "AbortError" });
  assert.ok(observed);
  assert.equal(controller.signal.aborted, false);
  assert.equal(existsSync(live), false);
  assert.equal(readdirSync(state).length, 1);
  await assert.rejects(check({ ...config, isRunning: async () => true }), /Already attempted/);
});

test("check T3 before launch and again on a quick success before recording a timing", async (t) => {
  const { repo, commit } = fixture(t);
  const state = join(repo, "attempts");
  const config = {
    repo,
    commit,
    state,
    provider: "docker",
    image: "test-image",
    script: "ci/test.sh",
  };
  await assert.rejects(check({ ...config, runId: "before", isRunning: async () => false }), {
    name: "AbortError",
  });
  assert.equal(existsSync(join(repo, "args")), false);
  process.env.MODE = "during-cleanup";
  writeFileSync(join(repo, "finish"), "ok");
  const isRunning = async () => !existsSync(join(repo, "cleaning"));
  await assert.rejects(check({ ...config, runId: "late", isRunning }), { name: "AbortError" });
  assert.ok(existsSync(join(repo, "cleaning")));
  assert.ok(!readdirSync(state).some((name) => name.endsWith(".timings")));
});

test("a new run can resume after cleanup and excludes status queries from its estimate", async (t) => {
  const { repo, commit } = fixture(t);
  process.env.MODE = "during-cleanup";
  writeFileSync(join(repo, "finish"), "ok");
  const slot = join(repo, "provider.active");
  writeFileSync(slot, "previous");
  let queries = 0;
  let clock = 0;
  t.mock.method(performance, "now", () => (clock += 100));
  const config = {
    repo,
    commit,
    state: repo,
    provider: "docker",
    image: "test-image",
    script: "ci/test.sh",
    runId: "next",
    isRunning: async () => {
      assert.equal(readFileSync(slot, "utf8"), "next");
      if (++queries === 1) clock += 3000;
      return true;
    },
  };
  await assert.rejects(check(config), /previous provider/);
  assert.equal(readFileSync(slot, "utf8"), "previous");
  assert.equal(existsSync(join(repo, "args")), false);
  rmSync(slot);
  const result = await check(config);
  assert.equal(result.exit, 0);
  assert.equal(result.elapsed, "0.1s");
  assert.ok(queries >= 2);
  assert.equal(existsSync(slot), false);
  const timings = readdirSync(repo).find((name) => name.endsWith(".timings"));
  assert.equal(JSON.parse(readFileSync(join(repo, timings), "utf8"))[0][1], 0.1);
});

test("a normal test exit cannot conceal a leaked container", async (t) => {
  const { run } = fixture(t);
  await assert.rejects(run("stuck"), /did not remove/);
});

test("the workflow names Docker containers separately for concurrent runs", async (t) => {
  const { repo, commit } = fixture(t);
  const names = [];
  for (const runId of ["morning", "afternoon"]) {
    await check({
      repo,
      commit,
      provider: "docker",
      image: "test-image",
      state: join(repo, "attempts"),
      script: "ci/test.sh",
      runId,
    });
    const args = readFileSync(join(repo, "args"), "utf8").trim().split("\n");
    const name = args[args.indexOf("--name") + 1];
    assert.match(name, /^potluck-t3-[0-9a-f]{24}$/);
    names.push(name);
  }
  assert.notEqual(names[0], names[1]);
});

test("remote Docker contexts cannot receive a local run", async (t) => {
  const { repo, run } = fixture(t);
  process.env.DOCKER_HOST = "tcp://example.invalid:2375";
  await assert.rejects(run("normal"), /local Unix socket/);
  assert.equal(existsSync(join(repo, "args")), false);
});
test("Git replacements do not alter the pinned Docker archive", async (t) => {
  const { repo, run, commit } = fixture(t);
  const git = (...args) => execFileSync("git", args, { cwd: repo });
  git("add", "version");
  git(
    "-c",
    "user.name=Example",
    "-c",
    "user.email=test@example.invalid",
    "commit",
    "-qm",
    "replacement",
  );
  git("replace", commit, "HEAD");
  await run("normal");
  assert.equal(readFileSync(join(repo, "received"), "utf8"), "pinned");
});

test("an unapproved size never starts Docker, and an explicit choice reaches the container", async (t) => {
  const { repo, commit } = fixture(t);
  const config = {
    repo,
    commit,
    provider: "docker",
    size: "2cpu",
    state: join(repo, "attempts"),
    image: "test-image",
    script: "ci/test.sh",
    runId: "pick-2",
  };
  await assert.rejects(check(config), /enabled size/);
  assert.ok(!existsSync(join(repo, "args")));
  const result = await check({ ...config, sizes: { docker: "1cpu,2cpu" } });
  assert.equal(result.size, "2cpu");
  assert.equal(result.sizeLabel, "2 CPUs");
  const args = readFileSync(join(repo, "args"), "utf8").trim().split("\n");
  assert.ok(args.includes("--cpus=2"));
  assert.ok(args.includes("--memory=512m"));
  assert.ok(args.includes("--network=none"));
  await assert.rejects(check({ ...config, size: "1cpu" }), /Already attempted/);
});

test("an abort during cleanup cannot return success or train the time estimate", async (t) => {
  const { repo, commit, controller } = fixture(t);
  process.env.MODE = "during-cleanup";
  const state = join(repo, "attempts");
  const cancelled = assert.rejects(
    check({
      repo,
      commit,
      provider: "docker",
      state,
      image: "test-image",
      script: "ci/test.sh",
      runId: "cancel-cleanup",
      signal: controller.signal,
    }),
    { name: "AbortError" },
  );
  for (let i = 0; i < 300 && !existsSync(join(repo, "cleaning")); i++) await delay(10);
  controller.abort();
  writeFileSync(join(repo, "finish"), "ok");
  await cancelled;
  assert.ok(existsSync(join(repo, "cleaning")));
  assert.deepEqual(
    readdirSync(state).filter((name) => name.endsWith(".timings")),
    [],
  );
});
