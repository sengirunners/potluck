import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import {
  chmodSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  statSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { runSengi } from "../lib/sengi.mjs";

const project = "pjkkmx0f2vke4h36nk9cm8v8q0";
const endpoint = "https://api.sengi.run/project/" + project + "/job";
const token = "pat-ak" + "3".repeat(24) + "-" + "A".repeat(32);
const id = "68a1bc91f072da146116ca18";
const jobId = "sj2bs3m8g0sf1mamjt7cbtnsvj";
const path = "/" + jobId;
const queued = {
  id: jobId,
  name: "potluck-t3-" + id,
  size: "standard-2",
  max_seconds: 120,
  queue_timeout_seconds: 60,
  state: "queued",
  started_at: null,
  finished_at: null,
  vm_destroyed_at: null,
  exit_code: null,
};
const cleanup = {
  id: jobId,
  state: "succeeded",
  started_at: "2026-12-29T09:00:00Z",
  finished_at: "2026-12-29T09:00:01Z",
  vm_destroyed_at: "2026-12-29T09:00:11Z",
  exit_code: 0,
};
const finished = { ...queued, ...cleanup };
const reply = (value, status = 200) => Response.json(value, { status });

function receipt(root, kind) {
  const file = join(root, queued.name + "." + kind + ".json");
  assert.equal(statSync(file).mode & 0o777, 0o600);
  return JSON.parse(readFileSync(file, "utf8"));
}

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), "sengi-t3-"));
  const repo = join(root, "project");
  const sengiTokenFile = join(root, "key");
  t.after(() => rmSync(root, { recursive: true, force: true }));
  mkdirSync(repo);
  writeFileSync(sengiTokenFile, token + "\n", { mode: 0o600 });
  for (const [name, value] of Object.entries({
    HOME: root,
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_CONFIG_GLOBAL: "/dev/null",
  })) {
    const old = process.env[name];
    process.env[name] = value;
    t.after(() => {
      if (old === undefined) delete process.env[name];
      else process.env[name] = old;
    });
  }
  const git = (...args) => execFileSync("git", args, { cwd: repo, encoding: "utf8" }).trim();
  git("init", "-q");
  const save = (body) => {
    writeFileSync(join(repo, "check.sh"), body);
    git("add", "check.sh");
    git(
      "-c",
      "user.name=Test",
      "-c",
      "user.email=test@example.invalid",
      "commit",
      "-qm",
      "fixture",
    );
    return git("rev-parse", "HEAD");
  };
  const commit = save('echo "pinned ${UNRELATED:-clean} ${POTLUCK_ARCHIVE:-clean}"\nexit 7\n');
  save("echo another\n");
  writeFileSync(join(repo, "check.sh"), "echo dirty\n");
  const calls = [];
  const controller = new AbortController();
  const routes = {
    POST: () => reply(queued),
    ["GET" + path]: () => reply(finished),
    ["GET" + path + "/logs"]: () => reply({ id: jobId, log: "ok" }),
    ["POST" + path + "/cancel"]: () => reply(queued),
    "GET?page_size=100": () => reply({ items: [] }),
  };
  t.mock.method(globalThis, "fetch", async (url, options) => {
    const route = options.method + url.slice(endpoint.length);
    calls.push({ ...options, route, url });
    return routes[route]();
  });
  const run = (overrides) =>
    runSengi({
      repo,
      commit,
      script: "check.sh",
      id,
      signal: controller.signal,
      sengiTokenFile,
      sengiProject: project,
      ...overrides,
    });
  return { root, repo, sengiTokenFile, run, calls, routes, controller, save };
}

test("Sengi runs only the pinned archive with a clean environment and waits for VM teardown", async (t) => {
  const { root, run, routes, calls } = fixture(t);
  let reads = 0;
  routes["GET" + path] = () =>
    reply({
      ...finished,
      exit_code: 7,
      state: "failed",
      vm_destroyed_at: reads++ ? finished.vm_destroyed_at : null,
    });
  routes["GET" + path + "/logs"] = () => reply({ id: jobId, log: "x".repeat(5000) + token });
  assert.deepEqual(await run({ state: root }), {
    exit: 7,
    output: "x".repeat(4086) + "[redacted]",
  });
  assert.deepEqual(receipt(root, "job"), { id: jobId });
  assert.deepEqual(receipt(root, "cleanup"), { ...cleanup, state: "failed", exit_code: 7 });
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST", "GET" + path, "GET" + path, "GET" + path + "/logs"],
  );
  for (const c of calls) {
    assert.ok(c.url.startsWith(endpoint));
    assert.equal(c.redirect, "error");
    assert.equal(c.headers.Authorization, "Bearer " + token);
    assert.ok(!c.body?.includes(token));
  }
  const { script, env, ...settings } = JSON.parse(calls[0].body);
  assert.deepEqual(settings, {
    size: "standard-2",
    name: "potluck-t3-" + id,
    max_seconds: 120,
    queue_timeout_seconds: 60,
  });
  assert.deepEqual(Object.keys(env).sort(), ["POTLUCK_ARCHIVE", "POTLUCK_DIGEST"]);
  assert.ok(!script.includes(env.POTLUCK_ARCHIVE));
  const execute = (overrides) =>
    spawnSync("/bin/bash", ["-c", script], {
      cwd: root,
      encoding: "utf8",
      env: {
        PATH: "/usr/bin:/bin:/sbin",
        TMPDIR: root,
        HOME: root,
        UNRELATED: "leaked",
        ...env,
        ...overrides,
      },
    });
  const guest = execute();
  assert.equal(guest.status, 7, guest.stderr);
  assert.equal(guest.stdout, "pinned clean clean\n");
  assert.equal(execute({ POTLUCK_DIGEST: "0".repeat(64) }).status, 125);
});

test("Sengi submits the selected size and verifies it through cleanup", async (t) => {
  const { run, calls, routes } = fixture(t);
  for (const size of ["standard-4", "standard-8"]) {
    calls.length = 0;
    routes.POST = () => reply({ ...queued, size });
    routes["GET" + path] = () => reply({ ...finished, size });
    assert.deepEqual(await run({ size }), { exit: 0, output: "ok" });
    const { script, env, ...settings } = JSON.parse(calls[0].body);
    assert.deepEqual(settings, {
      size,
      name: queued.name,
      max_seconds: 120,
      queue_timeout_seconds: 60,
    });
  }
});

test("Sengi refuses a different size even when the name matches during reconciliation", async (t) => {
  const { run, calls, routes } = fixture(t);
  routes["GET?page_size=100"] = () => reply({ items: [queued] });
  await assert.rejects(
    run({ size: "standard-4" }),
    (e) => e.message.includes(queued.name) && !e.message.includes(jobId),
  );
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST", "GET?page_size=100"],
  );
  calls.length = 0;
  routes.POST = () => reply({ ...queued, size: "standard-4" });
  await assert.rejects(run({ size: "standard-4" }), /cleanup unconfirmed/);
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST", "GET" + path, "POST" + path + "/cancel", "GET" + path],
  );
});

test("invalid source, project, credential or oversized input never reaches Sengi", async (t) => {
  const { run, calls, root, repo, sengiTokenFile, save } = fixture(t);
  for (const size of [null, "", 4, ["standard-2"], "standard-16", "small", "standard-4 "])
    await assert.rejects(run({ size }), /Invalid Sengi machine size/);
  for (const input of [
    { sengiProject: "../other" },
    { state: "relative" },
    { id: "../job" },
    { commit: "HEAD" },
    { script: "foo;echo" },
    { script: "../foo" },
    { script: "/tmp/check.sh" },
  ]) {
    await assert.rejects(run(input), /Invalid/);
  }
  await assert.rejects(run({ sengiTokenFile: join(repo, "check.sh") }), /outside/);
  await assert.rejects(run({ sengiTokenFile: "relative" }), /outside/);
  const alias = join(root, "alias");
  symlinkSync(sengiTokenFile, alias);
  await assert.rejects(run({ sengiTokenFile: alias }));
  chmodSync(sengiTokenFile, 0o644);
  await assert.rejects(run(), /private/);
  chmodSync(sengiTokenFile, 0o600);
  writeFileSync(sengiTokenFile, "sengi-non-job-key");
  await assert.rejects(run(), /personal/);
  writeFileSync(sengiTokenFile, token);
  await assert.rejects(run({ commit: save(token) }), /token found/);
  await assert.rejects(run({ commit: save(randomBytes(30000)) }), /environment limit/);
  await assert.rejects(run({ commit: save("x".repeat(3145728)) }), /maxBuffer/);
  await assert.rejects(run({ script: "a".repeat(65536) }), /64 KiB/);
  assert.equal(calls.length, 0);
});

test("a lost or mismatched create returns a lookup hint, never another submission or cancellation", async (t) => {
  const { root, run, calls, routes } = fixture(t);
  routes["GET?page_size=100"] = () => reply({ items: [queued] });
  for (const response of [
    () => {
      throw new Error(token);
    },
    () => reply({ error: token }, 403),
    () => reply({ ...queued, id: "../other" }),
    () => reply({ ...queued, name: "someone-else" }),
    () => reply({ ...queued, size: "standard-8" }),
  ]) {
    calls.length = 0;
    routes.POST = response;
    await assert.rejects(
      run({ state: root }),
      (e) =>
        e.message.includes(queued.name) && e.message.includes(jobId) && !e.message.includes(token),
    );
    assert.deepEqual(
      calls.map((c) => c.route),
      ["POST", "GET?page_size=100"],
    );
    assert.equal(existsSync(join(root, queued.name + ".job.json")), false);
    assert.equal(existsSync(join(root, queued.name + ".cleanup.json")), false);
  }
});

test("cancellation while submitting drains the create and checks for actual cleanup", async (t) => {
  const { root, controller, run, routes, calls } = fixture(t);
  routes.POST = () => {
    controller.abort();
    return reply(queued);
  };
  routes["GET" + path] = () =>
    reply({ ...finished, state: "cancelled", exit_code: null, started_at: null });
  await assert.rejects(run({ state: root }), { name: "AbortError" });
  assert.deepEqual(receipt(root, "job"), { id: jobId });
  assert.deepEqual(receipt(root, "cleanup"), {
    ...cleanup,
    state: "cancelled",
    exit_code: null,
    started_at: null,
  });
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST", "POST" + path + "/cancel", "GET" + path],
  );
  assert.ok(calls.every((c) => !c.signal.aborted));
});

for (const state of ["cancelled", "succeeded"]) {
  test("cancelling a running job preserves the actual outcome: " + state, async (t) => {
    const { root, controller, run, routes, calls } = fixture(t);
    const exit_code = state === "cancelled" ? null : 0;
    let beforeCancel;
    routes.POST = () => reply({ ...queued, log: token });
    routes["GET" + path] = () => {
      if (controller.signal.aborted) return reply({ ...finished, state, exit_code, extra: token });
      controller.abort();
      return reply({ ...queued, state: "running", started_at: finished.started_at });
    };
    routes["POST" + path + "/cancel"] = () => {
      beforeCancel = receipt(root, "job");
      return reply(queued);
    };
    await assert.rejects(run({ state: root }), { name: "AbortError" });
    assert.deepEqual(beforeCancel, { id: jobId });
    assert.deepEqual(receipt(root, "cleanup"), { ...cleanup, state, exit_code });
    assert.deepEqual(
      calls.map((c) => c.route),
      ["POST", "GET" + path, "POST" + path + "/cancel", "GET" + path],
    );
  });
}

test("receipt collisions neither overwrite records nor skip cleanup or repeat dispatch", async (t) => {
  const { root, run, calls } = fixture(t);
  const files = ["job", "cleanup"].map((kind) => join(root, queued.name + "." + kind + ".json"));
  for (const file of files) writeFileSync(file, "previous");
  await assert.rejects(run({ state: root }), (e) => e.message.includes(jobId));
  for (const file of files) assert.equal(readFileSync(file, "utf8"), "previous");
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST", "GET" + path],
  );
});

test("an unwritable record cannot interrupt cancellation or hide the original abort", async (t) => {
  const { root, run, calls, routes, controller } = fixture(t);
  routes.POST = () => {
    controller.abort();
    return reply(queued);
  };
  await assert.rejects(run({ state: join(root, "missing") }), { name: "AbortError" });
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST", "POST" + path + "/cancel", "GET" + path],
  );
});

test("a disconnected polling call still cancels and verifies the same job", async (t) => {
  const { run, routes, calls } = fixture(t);
  let read = false;
  routes["GET" + path] = () => {
    if (read) return reply(finished);
    read = true;
    throw new Error(token);
  };
  await assert.rejects(run(), /Sengi Jobs GET failed/);
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST", "GET" + path, "POST" + path + "/cancel", "GET" + path],
  );
});

test("wrong identities, missing receipts and malformed timestamps do not count as teardown", async (t) => {
  const { root, run, routes, calls } = fixture(t);
  for (const patch of [
    { id: "sj" + "3".repeat(24) },
    { name: "another" },
    { vm_destroyed_at: undefined },
    { vm_destroyed_at: "never" },
    { vm_destroyed_at: "2026-12-29T08:00:00Z" },
  ]) {
    calls.length = 0;
    routes["GET" + path] = () => reply({ ...finished, ...patch });
    const state = mkdtempSync(join(root, "state-"));
    await assert.rejects(run({ state }), /cleanup unconfirmed/);
    assert.deepEqual(receipt(state, "job"), { id: jobId });
    assert.equal(existsSync(join(state, queued.name + ".cleanup.json")), false);
    assert.ok(!calls.some((c) => c.route.endsWith("/logs")));
  }
});

test("only a verified test exit and logs for the same job produce a result", async (t) => {
  const { root, run, routes } = fixture(t);
  for (const patch of [
    { state: "expired" },
    { state: "cancelled" },
    { state: "timed_out" },
    { state: "error" },
    { state: "failed" },
    { exit_code: 7 },
    { state: "failed", exit_code: 125 },
    { state: "failed", exit_code: null },
    { started_at: null },
    { started_at: finished.vm_destroyed_at },
  ]) {
    routes["GET" + path] = () => reply({ ...finished, ...patch });
    await assert.rejects(run(), /without a verified test exit/);
  }
  routes["GET" + path] = () => reply(finished);
  for (const logs of [
    { id: "different", log: "ok" },
    { id: jobId, log: null },
  ]) {
    routes["GET" + path + "/logs"] = () => reply(logs);
    await assert.rejects(run(), /output/);
  }
  routes["GET" + path + "/logs"] = () => reply({ id: jobId, log: "ok\n" });
  assert.deepEqual(await run({ state: root }), { exit: 0, output: "ok\n" });
  assert.deepEqual(receipt(root, "job"), { id: jobId });
  assert.deepEqual(receipt(root, "cleanup"), cleanup);
});
