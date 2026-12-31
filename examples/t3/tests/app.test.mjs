import { execFileSync, spawnSync } from "node:child_process";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { request } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { startApp } from "../app.mjs";

// Match v0.1.18's bare list and wrapped show/start responses. Record every CLI argument.
const cli = `#!/usr/bin/env node
const fs = require("node:fs");
const args = process.argv.slice(2);
const path = require("node:path").join(process.env.T3CODE_HOME, "calls");
fs.appendFileSync(path, JSON.stringify(args) + "\\n");
const [group, action, id] = args;
const run = { workflow: "potluck-check", runId: "job", title: "a run", status: "completed" };
const emit = (obj) => console.log(JSON.stringify(obj));
if (group !== "workflow" || args.at(-1) !== "--json" ||
  args[args.indexOf("--base-dir") + 1] !== process.env.T3CODE_HOME) process.exit(2);
if (action === "start") emit({ run: { ...run, runId: "started" } });
else if (action === "show") emit({ run: { ...run, runId: id, result: { output: "long result" } } });
else if (action === "list") {
  const mode = fs.readFileSync(path + ".mode", "utf8");
  if (mode === "error") { console.error("private-path"); process.exit(1); }
  if (mode === "history") {
    if (!args.includes("--before")) {
      console.error("More runs follow: pass --before first for the next page.");
      emit([{...run, workflow: "unrelated", detail: "do not return"}, {...run, runId: "first", result: {status:"Tests failed"}}]);
    } else {
      if (!args.includes("first")) process.exit(3);
      emit(Array.from({length: 15}, (_, i) => ({ ...run, runId: String(i), result: {output: "test log"} })));
    }
  } else emit(mode === "empty" ? [] : [{...run, status: mode, result: null}]);
} else process.exit(4);
`;

async function fixture(
  t,
  { demo = false, extra = false, project = "", tokenFile = "", boatSizes = "" } = {},
) {
  const repo = mkdtempSync(join(tmpdir(), "potluck-app-"));
  t.after(() => rmSync(repo, { recursive: true, force: true }));
  const bin = join(repo, "fake-t3");
  writeFileSync(bin, cli, { mode: 0o700 });
  writeFileSync(join(repo, "potluck"), "#!/bin/sh\nexit 1\n", { mode: 0o700 });
  const env = {
    PATH: repo + ":" + process.env.PATH,
    POTLUCK_HOME: repo,
    POTLUCK_T3_OWNED_ONLY: "0",
    POTLUCK_T3_STATE: repo,
    POTLUCK_T3_BOAT_SIZES: boatSizes,
    POTLUCK_T3_DOCKER_SIZES: "",
    POTLUCK_T3_SENGI_SIZES: "",
    HOME: repo,
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_CONFIG_GLOBAL: "/dev/null",
    T3CODE_HOME: repo,
    T3_BIN: bin,
    POTLUCK_T3_REPO: repo,
    POTLUCK_T3_SCRIPT: "ci/test.sh",
    POTLUCK_T3_SENGI_PROJECT: project,
    POTLUCK_T3_SENGI_TOKEN_FILE: tokenFile,
    POTLUCK_T3_DOCKER_IMAGE: extra ? "node:22" : "",
    POTLUCK_T3_BOAT_KEY_FILE: extra ? join(repo, "private-path") : "",
  };
  for (const [key, value] of Object.entries(env)) {
    const old = process.env[key];
    process.env[key] = value;
    t.after(() => (old === undefined ? delete process.env[key] : (process.env[key] = old)));
  }
  const git = (...args) => execFileSync("git", args, { cwd: repo, encoding: "utf8" }).trim();
  const commit = () =>
    git(
      "-c",
      "user.name=Test",
      "-c",
      "user.email=test@example.invalid",
      "commit",
      "--allow-empty",
      "-qm",
      "test",
    );
  git("init", "-q", "-b", "sample");
  commit();
  const sha = git("rev-parse", "HEAD");
  const path = join(repo, "calls");
  writeFileSync(path, "");
  const mode = (value) => writeFileSync(path + ".mode", value);
  mode("empty");
  const app = await startApp(demo ? { demoFix: typeof demo === "function" ? demo : commit } : {});
  t.after(() => app.close());
  const { origin, hash } = new URL(app.url);
  assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/);
  const authorization = "Bearer " + hash.slice(1);
  const get = (url = "/api/state") => fetch(origin + url, { headers: { authorization } });
  const post = (body, url = "/api/run", headers = {}) =>
    fetch(origin + url, {
      method: "POST",
      headers: { authorization, origin, "Content-Type": "application/json", ...headers },
      body: JSON.stringify(body),
    });
  const calls = () => readFileSync(path, "utf8").split("\n").filter(Boolean).map(JSON.parse);
  return { origin, get, post, calls, mode, sha, authorization, app };
}

test("only allowlisted assets are public, API requires the private token, host and write origin", async (t) => {
  const { origin, get, post, calls, authorization } = await fixture(t);
  const mark = await fetch(origin + "/mark.svg");
  assert.equal(mark.status, 200);
  assert.equal(
    await mark.text(),
    readFileSync(new URL("../../../site/build/marks/tiffin.svg", import.meta.url), "utf8"),
  );
  for (const path of [
    "/",
    "/art.svg",
    "/sengi.png",
    "/boat.svg",
    "/docker.svg",
    "/app.js",
    "/app.css",
    "/fonts/geist.woff2",
    "/fonts/geist-mono.woff2",
  ]) {
    const asset = await fetch(origin + path);
    assert.equal(asset.status, 200);
    assert.ok((await asset.arrayBuffer()).byteLength > 0);
  }
  assert.equal(mark.headers.get("content-type"), "image/svg+xml");
  assert.match(mark.headers.get("content-security-policy"), /frame-ancestors 'none'/);
  assert.equal((await get("/app.mjs")).status, 404);
  assert.equal((await fetch(origin + "/api/state")).status, 401);
  assert.equal((await post({}, "/api/run", { authorization: "Bearer wrong" })).status, 401);
  const denied = await post({}, "/api/run", { origin: "https://elsewhere.invalid" });
  assert.equal(denied.status, 403);
  assert.equal(denied.headers.get("access-control-allow-origin"), null);
  const hostStatus = await new Promise((resolve, reject) => {
    request(
      origin + "/api/state",
      { headers: { authorization, host: "example.invalid" } },
      (res) => {
        res.resume();
        resolve(res.statusCode);
      },
    )
      .on("error", reject)
      .end();
  });
  assert.equal(hostStatus, 403);
  assert.equal((await post({}, "/api/fix")).status, 404);
  assert.equal((await post({ provider: "boat", commit: "aaa" })).status, 400);
  assert.equal((await post({ provider: "potluck", commit: "abc", script: "foo" })).status, 400);
  assert.equal((await post({ a: "x".repeat(1025) })).status, 400);
  assert.deepEqual(calls(), []);
});

test("Sengi needs both settings and only sends the provider and commit to T3", async (t) => {
  const project = "private-project";
  const tokenFile = "/private-path/job-token";
  for (const options of [{ project }, { tokenFile }, { project, tokenFile }]) {
    await t.test(Object.keys(options).join(" + "), async (t) => {
      const { get, post, sha, calls } = await fixture(t, { extra: true, ...options });
      const state = await (await get()).json();
      const input = { provider: "sengi", commit: sha };
      const enabled = Boolean(options.project && options.tokenFile);
      assert.deepEqual(
        state.providers,
        enabled ? ["potluck", "sengi", "docker", "boat"] : ["potluck", "docker", "boat"],
      );
      assert.equal((await post(input)).status, enabled ? 200 : 400);
      const launches = calls().filter((args) => args[1] === "start");
      assert.equal(launches.length, enabled ? 1 : 0);
      if (enabled) assert.deepEqual(JSON.parse(launches[0][6]), input);
      assert.doesNotMatch(JSON.stringify([state, calls()]), /private-project|private-path/);
    });
  }
});

test("the demo rejects --sengi without an internal project and absolute token file", (t) => {
  const demo = fileURLToPath(new URL("../demo.mjs", import.meta.url));
  const dir = mkdtempSync(join(tmpdir(), "potluck-demo-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  for (const [project, tokenFile] of [
    ["", "/key"],
    ["project", ""],
    ["project", "relative"],
  ]) {
    const result = spawnSync(process.execPath, [demo, "--pool", "--sengi"], {
      cwd: dir,
      encoding: "utf8",
      env: {
        HOME: dir,
        PATH: dir,
        POTLUCK_T3_SENGI_PROJECT: project,
        POTLUCK_T3_SENGI_TOKEN_FILE: tokenFile,
      },
    });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /POTLUCK_T3_SENGI_PROJECT.*POTLUCK_T3_SENGI_TOKEN_FILE/);
    assert.doesNotMatch(result.stdout, /Private demo directory/);
  }
});

test("history pages through other workflows, hydrates previews and never starts a job", async (t) => {
  const { get, mode, sha, calls } = await fixture(t, { extra: true });
  mode("history");
  const state = await (await get()).json();
  assert.deepEqual(state.providers, ["potluck", "docker", "boat"]);
  assert.equal(state.commit, sha);
  assert.equal(state.branch, "sample");
  assert.equal(state.demo, false);
  assert.equal(state.busy, false);
  assert.equal(state.runs.length, 12);
  assert.equal(state.runs[0].result.output, "long result");
  assert.equal(state.runs.at(-1).runId, "10");
  assert.doesNotMatch(JSON.stringify(state), /private-path|do not return/);
  await get();
  assert.deepEqual(
    calls().map((a) => a[1]),
    ["list", "list", "show", "list", "list"],
  );
  mode("error");
  const failed = await get();
  assert.equal(failed.status, 502);
  assert.doesNotMatch(await failed.text(), /private-path/);
});

test("refuses stale commits, busy runs and duplicate submits, launches only the pinned workflow", async (t) => {
  const { post, get, mode, calls, sha } = await fixture(t, { extra: true });
  const input = { provider: "boat", commit: sha };
  assert.equal((await post({ ...input, commit: "a".repeat(40) })).status, 409);
  mode("running");
  assert.equal((await (await get()).json()).busy, true);
  assert.equal((await post(input)).status, 409);
  mode("empty");
  const replies = await Promise.all([post(input), post(input)]);
  assert.deepEqual(replies.map((r) => r.status).sort(), [200, 409]);
  assert.deepEqual(await replies.find((r) => r.ok).json(), { runId: "started" });
  const launches = calls().filter((a) => a[1] === "start");
  assert.equal(launches.length, 1);
  const [args] = launches;
  assert.deepEqual(args.slice(0, 4), ["workflow", "start", "potluck-check", "--key"]);
  assert.match(args[4], /^[\da-f-]{36}$/);
  assert.equal(args[5], "--input");
  assert.deepEqual(JSON.parse(args[6]), input);
});

test("only an explicit demo callback can change the checkout, once and while idle", async (t) => {
  const { post, get, mode, sha } = await fixture(t, { demo: true });
  mode("waiting");
  assert.equal((await post({}, "/api/fix")).status, 409);
  mode("empty");
  const fixed = await (await post({}, "/api/fix")).json();
  const state = await (await get()).json();
  assert.equal(state.demo && state.fixed, true);
  assert.notEqual(fixed.commit, sha);
  assert.equal(fixed.commit, state.commit);
  assert.equal((await post({}, "/api/fix")).status, 409);
});

test("quit and run share the write lock until shutdown", async (t) => {
  const { app, mode, post, sha, calls } = await fixture(t);
  const args = { provider: "potluck", commit: sha };
  mode("running");
  assert.equal(await app.prepareToQuit(), false);
  mode("error");
  await assert.rejects(app.prepareToQuit());
  mode("empty");
  assert.equal((await post(args)).status, 200);
  const pending = app.prepareToQuit();
  assert.equal((await post(args)).status, 409);
  assert.equal(await pending, true);
  assert.equal((await post(args)).status, 409);
  assert.equal(calls().filter((a) => a[1] === "start").length, 1);
});

test("console stays busy through provider cleanup after T3 reports cancellation", async (t) => {
  const { app, mode, get, post, sha } = await fixture(t, { demo: true });
  mode("cancelled");
  const active = join(process.env.POTLUCK_T3_STATE, "provider.active");
  writeFileSync(active, "");
  assert.equal((await (await get()).json()).busy, true);
  assert.equal((await post({ provider: "potluck", commit: sha })).status, 409);
  assert.equal((await post({}, "/api/fix")).status, 409);
  assert.equal(await app.prepareToQuit(), false);
  rmSync(active);
  assert.equal((await (await get()).json()).busy, false);
  assert.equal(await app.prepareToQuit(), true);
});

test("quit refuses while a demo write is in progress", async (t) => {
  let release, entered;
  const started = new Promise((resolve) => {
    entered = resolve;
  });
  const hold = new Promise((resolve) => {
    release = resolve;
  });
  const { app, post } = await fixture(t, {
    demo: async () => {
      entered();
      await hold;
    },
  });
  const change = post({}, "/api/fix");
  await started;
  try {
    assert.equal(await app.prepareToQuit(), false);
  } finally {
    release();
  }
  assert.equal((await change).status, 200);
});

test("the console submits only opted-in machine sizes for the selected provider", async (t) => {
  const { get, post, calls, sha } = await fixture(t, { extra: true, boatSizes: "small,default" });
  const state = await (await get()).json();
  assert.deepEqual(
    state.options.filter((o) => o.provider === "boat").map((o) => [o.size, o.sizeLabel, o.timing]),
    [
      ["small", "2 vCPU", "No history"],
      ["default", "4 vCPU", "No history"],
    ],
  );
  const input = { provider: "boat", commit: sha, size: "default" };
  for (const size of ["large", "2cpu", "", null, 4, ["default"]])
    assert.equal((await post({ ...input, size })).status, 400);
  assert.equal((await post({ ...input, force: true })).status, 400);
  assert.equal((await post(input)).status, 200);
  const launches = calls().filter((args) => args[1] === "start");
  assert.equal(launches.length, 1);
  assert.deepEqual(JSON.parse(launches[0][6]), input);
});
