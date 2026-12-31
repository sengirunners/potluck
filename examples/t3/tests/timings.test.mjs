import { strict as assert } from "node:assert";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readdirSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { estimate, recordTiming } from "../lib/timings.mjs";

function fixture(t) {
  const repo = mkdtempSync(join(tmpdir(), "t3-timings-"));
  const previous = process.env.HOME;
  process.env.HOME = repo;
  t.after(() => {
    if (previous === undefined) delete process.env.HOME;
    else process.env.HOME = previous;
    rmSync(repo, { recursive: true, force: true });
  });
  return { repo, state: join(repo, "state"), script: "test.sh", image: "node:22", size: "small" };
}

test("show a last time until three samples, then nearest-rank p10 and p90 of the last 30", async (t) => {
  const config = fixture(t);
  const get = () => estimate(config, "boat", "abc");
  const save = (seconds) => recordTiming(config, "boat", "abc", seconds);
  for (const bad of [0, -1, Infinity, NaN, "4"]) await save(bad);
  assert.deepEqual(await get(), { count: 0 });
  await save(400);
  assert.deepEqual(await get(), { count: 1, last: 400 });
  await save(30);
  assert.deepEqual(await get(), { count: 2, last: 30 });
  await save(29);
  assert.deepEqual(await get(), { count: 3, low: 29, high: 400, last: 29 });
  for (let i = 28; i > 0; i--) await save(i);
  assert.deepEqual(await get(), { count: 30, low: 3, high: 27, last: 1 });
});

test("isolate providers, sizes, projects, scripts, workloads, images and checkouts", async (t) => {
  const config = fixture(t);
  await recordTiming(config, "docker", "abc", 4.56);
  for (const changes of [
    { repo: config.state },
    { script: "other.sh" },
    { batch: true },
    { image: "node:24" },
    { size: "large" },
  ])
    assert.deepEqual(await estimate({ ...config, ...changes }, "docker", "abc"), { count: 0 });
  assert.deepEqual(await estimate(config, "docker", "def"), { count: 0 });
  assert.deepEqual(await estimate(config, "sengi", "abc"), { count: 0 });
  await recordTiming({ ...config, sengiProject: "one" }, "sengi", "abc", 20);
  const other = await estimate({ ...config, sengiProject: "two" }, "sengi", "abc");
  assert.equal(other.count, 0);
});

test("only a matching regular script in the pinned tree can share times across revisions", async (t) => {
  const config = fixture(t);
  const { repo, script } = config;
  const git = (...args) =>
    execFileSync("git", args, {
      cwd: repo,
      env: { HOME: repo, PATH: process.env.PATH, GIT_CONFIG_NOSYSTEM: "1" },
      encoding: "utf8",
    }).trim();
  const commit = () => {
    git("add", script, "other");
    git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "test");
    return git("rev-parse", "HEAD");
  };
  git("init", "-q");
  writeFileSync(join(repo, script), "echo test");
  writeFileSync(join(repo, "other"), "one");
  const first = commit();
  writeFileSync(join(repo, "other"), "two");
  const second = commit();
  writeFileSync(join(repo, script), "echo changed");
  const third = commit();
  await recordTiming(config, "boat", first, 12.3);
  assert.deepEqual(await estimate(config, "boat", second), { count: 1, last: 12.3 });
  assert.deepEqual(await estimate(config, "boat", third), { count: 0 });
  rmSync(join(repo, script));
  symlinkSync("other", join(repo, script));
  const link = commit();
  await recordTiming(config, "boat", link, 10);
  writeFileSync(join(repo, "other"), "three");
  assert.deepEqual(await estimate(config, "boat", commit()), { count: 0 });
});

test("keep private local timings and disregard expired, future or corrupt samples", async (t) => {
  const config = fixture(t);
  const get = () => estimate(config, "boat", "abc");
  await recordTiming(config, "boat", "abc", 12);
  const file = join(config.state, readdirSync(config.state)[0]);
  assert.equal(statSync(file).mode & 0o777, 0o600);
  const now = Date.now();
  const day = 86400000;
  writeFileSync(
    file,
    JSON.stringify([[now - 31 * day, 1], [now - 29 * day, 2], [now + day, 3], [now, -1], null]),
  );
  assert.deepEqual(await get(), { count: 1, last: 2 });
  for (const contents of ["{", "null", "{}", " ".repeat(4096) + JSON.stringify([[now, 1]])]) {
    writeFileSync(file, contents);
    assert.deepEqual(await get(), { count: 0 });
  }
  await recordTiming(config, "boat", "abc", 3);
  assert.deepEqual(await get(), { count: 1, last: 3 });
});

test("Potluck samples need a known pool and never follow a pool switch", async (t) => {
  const config = fixture(t);
  const save = (poolIdentity, seconds) =>
    recordTiming({ ...config, poolIdentity }, "potluck", "abc", seconds);
  const get = (poolIdentity) => estimate({ ...config, poolIdentity }, "potluck", "abc");
  await save("first", 4);
  assert.deepEqual(await get("second"), { count: 0 });
  await save("second", 11);
  for (const unknown of [undefined, null, "", " ", 1]) {
    await save(unknown, 100);
    assert.deepEqual(await get(unknown), { count: 0 });
  }
  assert.equal(readdirSync(config.state).length, 2);
  assert.deepEqual(await get("first"), { count: 1, last: 4 });
  assert.deepEqual(await get("second"), { count: 1, last: 11 });
});
