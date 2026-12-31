import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import {
  chmodSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { check } from "../lib/check.mjs";
import { runBoat } from "../lib/boat.mjs";

const origin = "https://boat.dev/api/v1";
const box = "bx_23456789";
const path = "/sandboxes/" + box;
const policy = "GET " + path + "/network?include=inboundAllow";
const net = { mode: "deny", inbound: "boat-only", inboundAllow: [], status: "enforced" };
const id = "1234567890abcdef12345678";
const key = "boat_test_only";
const sandbox = {
  id: box,
  state: "ready",
  visibility: "private",
  monitoring: false,
  snapshots: false,
  labels: { "potluck-t3": id },
};
const operation = {
  id: "bdop_" + "a".repeat(32),
  kind: "sandbox",
  targetId: box,
  status: "completed",
};
const deletion = "/deletion-operations/" + operation.id;
const result = {
  type: "command.finished",
  success: true,
  exitCode: 0,
  stdout: "pass",
  stderr: "",
  timedOut: false,
};

function reply(body, status = 200) {
  return Response.json({ ok: true, ...body }, { status });
}

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), "boat-test-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  for (const [name, value] of Object.entries({ HOME: root, GIT_CONFIG_NOSYSTEM: "1" })) {
    const old = process.env[name];
    process.env[name] = value;
    t.after(() => {
      if (old === undefined) delete process.env[name];
      else process.env[name] = old;
    });
  }
  const repo = join(root, "shop");
  const boatKeyFile = join(root, "boat.key");
  mkdirSync(repo);
  writeFileSync(boatKeyFile, key + "\n", { mode: 0o600 });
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
  const commit = save('echo "pinned ${SHOULD_BE_UNSET:-clean}"\nexit 7\n');
  writeFileSync(join(repo, "check.sh"), "echo dirty\n");
  const controller = new AbortController();
  const calls = [];
  const routes = {
    "POST /sandboxes": () =>
      reply({ type: "sandbox.created", status: "provisioning", sandbox }, 202),
    ["GET " + path]: () => reply({ type: "sandbox.info", sandbox }),
    [policy]: () => reply({ type: "network.info", network: net }),
    ["POST " + path + "/commands"]: () => reply(result),
    ["DELETE " + path]: () => reply({ type: "sandbox.deleting", operation }, 202),
    ["GET " + deletion]: () => reply({ type: "deletion.operation", operation }),
  };
  t.mock.method(globalThis, "fetch", async (url, options) => {
    const route = options.method + " " + url.slice(origin.length);
    calls.push({ ...options, url, route });
    return routes[route]();
  });
  const run = (overrides) =>
    runBoat({
      repo,
      commit,
      id,
      script: "check.sh",
      boatKeyFile,
      signal: controller.signal,
      ...overrides,
    });
  return { root, repo, commit, boatKeyFile, controller, calls, routes, run, save };
}

test("Boat waits for policy enforcement, runs the pinned archive and confirms deletion", async (t) => {
  const { calls, routes, root, run } = fixture(t);
  let ready = false;
  routes[policy] = () => {
    const network = ready ? net : { ...net, status: "pending" };
    ready = true;
    return reply({ type: "network.info", network });
  };
  routes["POST " + path + "/commands"] = () =>
    reply({ ...result, success: false, exitCode: 7, stdout: "x".repeat(5000), stderr: "end" });
  routes["DELETE " + path] = () =>
    reply({ type: "sandbox.deleting", operation: { ...operation, status: "pending" } }, 202);
  assert.deepEqual(await run(), { exit: 7, output: "x".repeat(4093) + "end" });
  assert.deepEqual(
    calls.map((c) => c.route),
    [
      "POST /sandboxes",
      "GET " + path,
      policy,
      "GET " + path,
      policy,
      "POST " + path + "/commands",
      "DELETE " + path,
      "GET " + deletion,
    ],
  );
  for (const call of calls) {
    assert.ok(call.url.startsWith(origin + "/"));
    assert.equal(call.redirect, "error");
    assert.equal(call.headers.Authorization, "Bearer " + key);
    assert.ok(!call.body?.includes(key));
  }
  assert.equal(calls[0].headers["Idempotency-Key"], "potluck-t3-" + id);
  assert.deepEqual(JSON.parse(calls[0].body), {
    type: "small",
    ttlSeconds: 300,
    labels: { "potluck-t3": id },
    visibility: "private",
    noEnv: true,
    snapshots: false,
    monitoring: false,
    network: { mode: "deny", inbound: "boat-only", inboundAllow: [] },
  });
  assert.equal(calls[6].headers["X-Ascii-Confirm-Delete"], box);
  const { command, stdin, timeoutSeconds } = JSON.parse(calls[5].body);
  assert.equal(timeoutSeconds, 120);
  // Execute the exact shell payload against our temporary test repository.
  const execute = (input) =>
    spawnSync("/bin/sh", ["-c", command], {
      cwd: root,
      input,
      encoding: "utf8",
      env: { HOME: root, TMPDIR: root, PATH: "/usr/bin:/bin:/sbin", SHOULD_BE_UNSET: "exposed" },
    });
  const ran = execute(stdin);
  assert.equal(ran.status, 7, ran.stderr);
  assert.equal(ran.stdout, "pinned clean\n");
  assert.equal(execute(stdin.slice(0, -12)).status, 125);
});

test("Boat sends the selected size with the same attempt key and limits", async (t) => {
  const { calls, routes, run } = fixture(t);
  for (const size of ["default", "large", "xlarge"]) {
    calls.length = 0;
    const selected = { ...sandbox, type: size };
    routes["POST /sandboxes"] = () => reply({ type: "sandbox.created", sandbox: selected }, 202);
    routes["GET " + path] = () => reply({ type: "sandbox.info", sandbox: selected });
    assert.deepEqual(await run({ size }), { exit: 0, output: "pass" });
    const input = JSON.parse(calls[0].body);
    assert.equal(input.type, size);
    assert.equal(input.ttlSeconds, 300);
    assert.equal(calls[0].headers["Idempotency-Key"], "potluck-t3-" + id);
    assert.equal(calls.at(-1).route, "DELETE " + path);
  }
});

test("Boat cleans up a confirmed sandbox without sending code on a size mismatch", async (t) => {
  const { calls, routes, run } = fixture(t);
  const wrong = { ...sandbox, type: "small" };
  const create = routes["POST /sandboxes"];
  routes["POST /sandboxes"] = () => reply({ type: "sandbox.created", sandbox: wrong }, 202);
  await assert.rejects(run({ size: "large" }), /different machine size/);
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST /sandboxes", "DELETE " + path],
  );
  calls.length = 0;
  routes["POST /sandboxes"] = create;
  routes["GET " + path] = () => reply({ type: "sandbox.info", sandbox: wrong });
  await assert.rejects(run({ size: "large" }), /different machine size/);
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST /sandboxes", "GET " + path, "DELETE " + path],
  );
});

test("Boat never allocates for an invalid key, checkout, command or oversized archive", async (t) => {
  const { boatKeyFile, repo, root, calls, run, save } = fixture(t);
  for (const size of [null, "", 4, ["small"], "standard-2", "LARGE", "large "])
    await assert.rejects(run({ size }), /Invalid Boat machine size/);
  await assert.rejects(run({ boatKeyFile: "relative" }), /outside/);
  await assert.rejects(run({ boatKeyFile: join(repo, "check.sh") }), /outside/);
  const alias = join(root, "alias");
  symlinkSync(boatKeyFile, alias);
  await assert.rejects(run({ boatKeyFile: alias }));
  chmodSync(boatKeyFile, 0o644);
  await assert.rejects(run(), /private/);
  chmodSync(boatKeyFile, 0o600);
  await assert.rejects(run({ commit: "f".repeat(40) }), /archive/);
  await assert.rejects(run({ script: "a;echo" }), /script/);
  await assert.rejects(run({ commit: save(key) }), /key found/);
  await assert.rejects(run({ commit: save("x".repeat(3 * 1024 * 1024)) }), /maxBuffer/);
  assert.equal(calls.length, 0);
});

test("Boat reports a lost create by label and never deletes an ambiguous target", async (t) => {
  const { calls, routes, run } = fixture(t);
  for (const response of [
    () => {
      throw new Error(key);
    },
    () => reply({ ok: false, message: key }, 403),
    () => reply({ type: "sandbox.created", sandbox: { id: "../other" } }, 202),
    () => reply({ type: "sandbox.created", sandbox: { id: [box] } }, 202),
    () =>
      reply(
        { type: "sandbox.created", sandbox: { ...sandbox, labels: { "potluck-t3": "other" } } },
        202,
      ),
  ]) {
    routes["POST /sandboxes"] = response;
    await assert.rejects(
      run(),
      (err) => err.message.includes("potluck-t3=" + id) && !err.message.includes(key),
    );
  }
  assert.deepEqual(
    calls.map((c) => c.route),
    Array(5).fill("POST /sandboxes"),
  );
});

test("Boat won't send code when the requested sandbox restrictions are missing", async (t) => {
  const { calls, routes, run } = fixture(t);
  for (const network of [
    { ...net, mode: "open" },
    { ...net, inboundAllow: undefined },
    { ...net, inboundAllow: ["192.0.2.1"] },
    { ...net, status: "failed" },
  ]) {
    calls.length = 0;
    routes[policy] = () => reply({ type: "network.info", network });
    await assert.rejects(run(), /restrictions|enforce/);
    assert.deepEqual(
      calls.map((c) => c.route),
      ["POST /sandboxes", "GET " + path, policy, "DELETE " + path],
    );
  }
});

test("matching run IDs in different homes get independent Boat allocations", async (t) => {
  const { root, repo, commit, boatKeyFile, routes, calls } = fixture(t);
  routes["POST /sandboxes"] = () =>
    reply(
      {
        type: "sandbox.created",
        sandbox: { ...sandbox, labels: JSON.parse(calls.at(-1).body).labels },
      },
      202,
    );
  const ids = [];
  for (const home of ["one", "two"]) {
    const state = join(root, home);
    const args = {
      repo,
      commit,
      boatKeyFile,
      state,
      provider: "boat",
      runId: "reused",
      script: "check.sh",
    };
    await check(args);
    await assert.rejects(check(args), /Already attempted/);
    const files = readdirSync(state).filter((name) => /^[0-9a-f]{24}$/.test(name));
    assert.equal(files.length, 1);
    const { boatAttempt } = JSON.parse(readFileSync(join(state, files[0]), "utf8"));
    assert.match(boatAttempt, /^[0-9a-f]{24}$/);
    ids.push("potluck-t3-" + boatAttempt);
  }
  assert.notEqual(ids[0], ids[1]);
  assert.deepEqual(
    calls.filter((c) => c.route === "POST /sandboxes").map((c) => c.headers["Idempotency-Key"]),
    ids,
  );
});

test("Boat never reissues a command after a timeout or ambiguous response", async (t) => {
  const { calls, routes, run } = fixture(t);
  for (const response of [
    () => reply({ ...result, timedOut: true }),
    () => reply({ ...result, signal: "SIGKILL" }),
    () => reply({ ...result, exitCode: 4 }),
    () => reply({ ...result, exitCode: null, success: false }),
    () => reply({ ok: false, message: key }, 502),
  ]) {
    calls.length = 0;
    routes["POST " + path + "/commands"] = response;
    await assert.rejects(
      run(),
      (err) => /normal test exit|HTTP 502/.test(err.message) && !err.message.includes(key),
    );
    assert.deepEqual(
      calls.map((c) => c.route),
      ["POST /sandboxes", "GET " + path, policy, "POST " + path + "/commands", "DELETE " + path],
    );
  }
});

test("Boat cancellation during creation still retrieves the id and deletes the VM", async (t) => {
  const { calls, routes, controller, run } = fixture(t);
  const create = routes["POST /sandboxes"];
  routes["POST /sandboxes"] = () => {
    controller.abort();
    return create();
  };
  await assert.rejects(run(), { name: "AbortError" });
  assert.deepEqual(
    calls.map((c) => c.route),
    ["POST /sandboxes", "DELETE " + path],
  );
  assert.equal(calls[1].signal.aborted, false);
});

test("Boat requires the same operation and target, even after a successful command", async (t) => {
  const { routes, run } = fixture(t);
  routes["DELETE " + path] = () =>
    reply({ operation: { ...operation, status: "processing" } }, 202);
  routes["GET " + deletion] = () => reply({ operation: { ...operation, targetId: "bx_87654329" } });
  await assert.rejects(run(), /deletion unconfirmed for bx_23456789 .*Wrong deletion target/);
  routes["DELETE " + path] = () => reply({ operation: { ...operation, status: "blocked" } }, 202);
  await assert.rejects(run(), /deletion unconfirmed.*blocked/);
});

test("Boat returns a clean result only after deletion and redacts an echoed key", async (t) => {
  const { run, routes, calls } = fixture(t);
  routes["POST " + path + "/commands"] = () => reply({ ...result, stdout: "PASS " + key });
  assert.deepEqual(await run(), { exit: 0, output: "PASS [redacted]" });
  assert.equal(calls.at(-1).route, "DELETE " + path);
  routes["DELETE " + path] = () => reply({ ok: false, message: key }, 403);
  await assert.rejects(
    run(),
    (error) => /deletion unconfirmed.*HTTP 403/.test(error.message) && !error.message.includes(key),
  );
});

test("Boat abandons an interrupted command but still confirms removal", async (t) => {
  const { calls, controller, run, routes } = fixture(t);
  routes["POST " + path + "/commands"] = () => {
    controller.abort();
    throw new Error("Interrupted while the VM could still be running");
  };
  await assert.rejects(run(), { name: "AbortError" });
  assert.equal(calls.at(-1).route, "DELETE " + path);
  assert.equal(calls.at(-1).signal.aborted, false);
});
