#!/usr/bin/env node
// Demo-only launcher. Run app.mjs on its own to use an existing checkout and T3 server.
import { execFileSync, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import {
  closeSync,
  cpSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  openSync,
  readFileSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { isAbsolute, join, resolve } from "node:path";
import { createInterface } from "node:readline";
import { setTimeout as delay } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { startApp } from "./app.mjs";

// Never edit an existing checkout. The tracked fixture always contains the fix.
export function demoCheckout(work, { batch = false } = {}) {
  const repo = join(work, "rolloff-dispatch");
  mkdirSync(repo);
  for (const file of ["dispatch.py", "test_dispatch.py", "ci/test.sh"])
    cpSync(new URL("./fixture/" + file, import.meta.url), join(repo, file));
  const path = join(repo, "dispatch.py");
  const correct = readFileSync(path, "utf8");
  const broken = correct.replace("start < job.end and job.start < end", "start == job.start");
  if (broken === correct) throw new Error("Unexpected dispatch fixture.");
  const git = (...args) =>
    execFileSync(
      "git",
      [
        "-c",
        "core.hooksPath=/dev/null",
        "-c",
        "user.email=demo@example.invalid",
        "-c",
        "user.name=Demo",
        "-c",
        "commit.gpgSign=false",
        ...args,
      ],
      { cwd: repo },
    );
  git("init", "-q", "-b", "main");
  if (batch) {
    cpSync(new URL("./fixture/route_batch.py", import.meta.url), join(repo, "route_batch.py"));
    cpSync(new URL("./fixture/ci/batch.sh", import.meta.url), join(repo, "ci/test.sh"));
    git("add", "dispatch.py", "test_dispatch.py", "ci/test.sh", "route_batch.py");
    git("commit", "-qm", "Validate dispatch and optimize 10,000 roll-off routes");
    return { repo };
  }
  writeFileSync(path, broken);
  git("add", "dispatch.py", "test_dispatch.py", "ci/test.sh");
  git("commit", "-qm", "Reproduce the overlapping pickup");
  const demoFix = () => {
    writeFileSync(path, correct);
    git("commit", "-qm", "Reject overlapping jobs on the same truck", "--", "dispatch.py");
  };
  return { repo, demoFix };
}

const usage = `node demo.mjs (--local-vm | --pool) [--batch] [--sengi] [--docker] [--boat] [--owned]
--batch     Start in T3 Workflows with 10,000 routes and optional local preview.
--owned     Confirm that your configured pool is yours and has no provider fee.
--local-vm  Create a private one-slot Tart pool on an Apple silicon Mac.
--pool      Use the configured Potluck pool. Its normal usage policies apply.
--sengi     Offer internal Sengi Jobs with POTLUCK_T3_SENGI_PROJECT and POTLUCK_T3_SENGI_TOKEN_FILE.
--docker    Offer local Docker with a cached node:22 image.
--boat      Offer Boat with POTLUCK_T3_BOAT_KEY_FILE. Boat usage can cost money.
Use T3_DEMO_BIN for an installed T3 Code 0.1.18. Otherwise npm installs it temporarily.`;

async function main() {
  const args = new Set(process.argv.slice(2));
  if (args.has("--help")) return console.log(usage);
  const local = args.has("--local-vm");
  if (
    local === args.has("--pool") ||
    [...args].some(
      (k) =>
        !["--pool", "--local-vm", "--batch", "--owned", "--sengi", "--docker", "--boat"].includes(
          k,
        ),
    )
  )
    throw new Error(usage);
  if (local && (process.platform !== "darwin" || process.arch !== "arm64"))
    throw new Error("Use --pool with a configured Linux sandbox.");
  const env = process.env;
  if (local && env.POTLUCK_BOX_CREDENTIAL)
    throw new Error("Use --pool inside a configured Potluck box.");
  const port = Number(env.T3_DEMO_PORT || 16352);
  if (!Number.isInteger(port) || port < 1024 || port > 65535)
    throw new Error("Set T3_DEMO_PORT to an unused port between 1024 and 65535.");
  const sizes = {
    sengi: env.POTLUCK_T3_SENGI_SIZES,
    boat: env.POTLUCK_T3_BOAT_SIZES,
    docker: env.POTLUCK_T3_DOCKER_SIZES,
  };
  const project = env.POTLUCK_T3_SENGI_PROJECT;
  const tokenFile = env.POTLUCK_T3_SENGI_TOKEN_FILE;
  if (args.has("--sengi") && (!project?.trim() || !isAbsolute(tokenFile || "")))
    throw new Error(
      "Set POTLUCK_T3_SENGI_PROJECT and an absolute POTLUCK_T3_SENGI_TOKEN_FILE path before enabling Sengi.",
    );
  const key = env.POTLUCK_T3_BOAT_KEY_FILE;
  if (args.has("--boat") && !isAbsolute(key || ""))
    throw new Error("Set POTLUCK_T3_BOAT_KEY_FILE to an absolute path before enabling Boat.");

  process.umask(0o077);
  const work = mkdtempSync(
    join(process.platform === "darwin" ? "/private/tmp" : tmpdir(), "t3-dispatch-"),
  );
  console.log("Private demo directory " + work);
  for (const name of Object.keys(env)) {
    if (/^(GIT_|T3CODE_|POTLUCK_T3_|VITE_DEV_SERVER_URL$|BOAT_API_KEY$)/.test(name))
      delete env[name];
  }
  const batch = args.has("--batch");
  const { repo, demoFix } = demoCheckout(work, { batch });
  const home = join(work, "t3");
  const flows = join(home, "workflows");
  const bin = env.T3_DEMO_BIN
    ? resolve(env.T3_DEMO_BIN)
    : join(work, "runtime/node_modules/.bin/t3");
  Object.assign(env, {
    T3_BIN: bin,
    T3CODE_HOME: home,
    POTLUCK_T3_HOME: home,
    T3CODE_WORKFLOWS: flows,
    T3CODE_DISABLE_TELEMETRY: "1",
    POTLUCK_T3_REPO: repo,
    POTLUCK_T3_STATE: join(work, "attempts"),
  });
  if (local)
    Object.assign(env, {
      POTLUCK_HOME: join(work, "pool"),
      POTLUCK_DAEMONS_DIR: join(work, "daemons"),
    });
  if (local || args.has("--owned")) {
    env.POTLUCK_T3_OWNED = "1";
    if (!args.has("--sengi") && !args.has("--boat")) env.POTLUCK_T3_OWNED_ONLY = "1";
  }
  for (const [provider, setting] of Object.entries(sizes)) {
    if (args.has("--" + provider) && setting)
      env["POTLUCK_T3_" + provider.toUpperCase() + "_SIZES"] = setting;
  }
  if (batch) env.POTLUCK_T3_BATCH = "1";
  if (args.has("--sengi")) {
    env.POTLUCK_T3_SENGI_PROJECT = project;
    env.POTLUCK_T3_SENGI_TOKEN_FILE = tokenFile;
  }
  if (args.has("--boat")) env.POTLUCK_T3_BOAT_KEY_FILE = key;
  const cmd = (name, argv, stdio = "pipe") =>
    execFileSync(name, argv, { cwd: work, encoding: "utf8", stdio });
  const pot = (...argv) => cmd("potluck", argv, "inherit");
  cmd("potluck", ["--version"]);
  if (args.has("--docker")) {
    cmd("docker", ["image", "inspect", "node:22", "--format", "{{.Id}}"]);
    env.POTLUCK_T3_DOCKER_IMAGE = "node:22";
  }
  mkdirSync(flows, { recursive: true });
  mkdirSync(join(home, "userdata"));
  for (const f of ["potluck-check.ts", "lib"])
    cpSync(new URL("./" + f, import.meta.url), join(flows, f), { recursive: true });
  writeFileSync(
    join(home, "userdata/settings.json"),
    JSON.stringify({ workflowsEnabled: true, telemetryTier: "off" }),
  );
  if (!env.T3_DEMO_BIN) {
    console.log("Installing stock T3 Code 0.1.18 in the private directory…");
    cmd(
      "npm",
      [
        "install",
        "--prefix",
        join(work, "runtime"),
        "--ignore-scripts",
        "--no-audit",
        "--no-fund",
        "--no-save",
        "t3@0.1.18",
      ],
      "inherit",
    );
  }
  if (!/\bv?0\.1\.18\b/.test(cmd(bin, ["--version"]))) throw new Error("Use T3 Code 0.1.18.");

  let server,
    exited,
    app,
    terminal,
    startedPool = false;
  const shutdown = new AbortController();
  const done = once(shutdown.signal, "abort");
  const stop = () => shutdown.abort();
  process.once("SIGINT", stop);
  process.once("SIGTERM", stop);
  try {
    if (local) {
      console.log(
        "Starting one private Potluck VM slot. The first run may download a Linux image.",
      );
      startedPool = true;
      pot("create", "trial", "--via", "tunnel");
      pot(
        "host",
        "trial",
        "--layer",
        "tart",
        "--with",
        "small-linux",
        "--root=false",
        "--sizes",
        "c1m2",
        "--name-prefix",
        "demo",
        "--linux-slots",
        "1",
        "--state-dir",
        join(work, "state"),
        "--reclaim-idle-s",
        "0",
        "--no-sudo",
      );
    }
    const log = openSync(join(work, "t3.log"), "wx");
    server = spawn(
      bin,
      [
        "serve",
        "--no-browser",
        "--base-dir",
        home,
        "--host",
        "127.0.0.1",
        "--port",
        String(port),
        repo,
      ],
      { cwd: repo, stdio: ["ignore", log, log] },
    );
    closeSync(log);
    exited = once(server, "close")
      .catch(() => {})
      .then(stop);
    const path = join(home, "userdata/server-runtime.json");
    for (let n = 0; !shutdown.signal.aborted && !existsSync(path) && n < 240; n++) await delay(250);
    if (!existsSync(path))
      throw new Error("T3 did not start. Check t3.log or try another T3_DEMO_PORT.");
    const runtime = JSON.parse(readFileSync(path, "utf8"));
    if (runtime.port !== port || runtime.host !== "127.0.0.1")
      throw new Error("Unexpected T3 address.");
    if (batch) cmd(bin, ["project", "add", "--base-dir", home, repo]);
    app = await startApp({ demoFix });
    console.log("Private Potluck console " + app.url);
    const launch = () => {
      const result = JSON.parse(
        cmd(bin, [
          "workflow",
          "start",
          "potluck-check",
          "--key",
          randomUUID(),
          "--input",
          "{}",
          "--base-dir",
          home,
          "--json",
        ]),
      );
      console.log(
        "Open T3 Workflows http://127.0.0.1:" +
          port +
          "/workflows?run=" +
          encodeURIComponent(result.run.runId),
      );
    };
    if (batch) {
      const pairing = readFileSync(join(work, "t3.log"), "utf8").match(
        /Pairing URL: (http:\/\/127\.0\.0\.1:\d+\/pair#\S+)/,
      );
      if (pairing) console.log("Pair privately first (do not share) " + pairing[1]);
      launch();
      console.log("Type r and press Enter for another T3 run.");
    }
    console.log("When finished, type q and press Enter to stop the demo.");
    terminal = createInterface({ input: process.stdin });
    terminal.on("line", async (line) => {
      if (batch && line.trim().toLowerCase() === "r") {
        try {
          launch();
        } catch {
          console.error("Could not start. Check T3 Workflows.");
        }
        return;
      }
      if (line.trim().toLowerCase() !== "q") return;
      try {
        if (!(await app.prepareToQuit())) {
          console.log("Wait for the workflow and provider cleanup before quitting.");
          return;
        }
      } catch {
        console.error("Could not check for unfinished runs. Check T3 before trying again.");
        return;
      }
      stop();
    });
    terminal.on("SIGINT", stop);
    await done;
  } finally {
    terminal?.close();
    await app?.close();
    // The npm launcher forwards SIGTERM. It treats SIGINT as a terminal broadcast.
    if (server && server.exitCode === null && server.signalCode === null) {
      server.kill("SIGTERM");
      await exited;
    }
    if (startedPool) {
      try {
        pot("host", "stop");
      } finally {
        pot("daemon", "stop");
      }
    }
    console.log("After checking cleanup, discard this private demo directory: " + work);
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((error) => {
    console.error(error.message);
    process.exitCode = 1;
  });
}
