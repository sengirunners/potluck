import { spawn, execFile } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { mkdir, writeFile } from "node:fs/promises";
import { homedir } from "node:os";
import { isAbsolute, join } from "node:path";
import { promisify, stripVTControlCharacters } from "node:util";

import { whileRunning } from "./active.mjs";
import { poolIdentity } from "./capacity.mjs";
import { selectedSize, sizeLabel } from "./sizes.mjs";
import { fee, remember } from "./usage.mjs";

const exec = promisify(execFile);

export function settings(env = process.env) {
  return {
    owned: env.POTLUCK_T3_OWNED === "1",
    ownedOnly: env.POTLUCK_T3_OWNED_ONLY === "1",
    batch: env.POTLUCK_T3_BATCH === "1",
    repo: env.POTLUCK_T3_REPO,
    script: env.POTLUCK_T3_SCRIPT ?? "ci/test.sh",
    image: env.POTLUCK_T3_DOCKER_IMAGE,
    sizes: {
      docker: env.POTLUCK_T3_DOCKER_SIZES,
      sengi: env.POTLUCK_T3_SENGI_SIZES,
      boat: env.POTLUCK_T3_BOAT_SIZES,
    },
    boatKeyFile: env.POTLUCK_T3_BOAT_KEY_FILE,
    sengiProject: env.POTLUCK_T3_SENGI_PROJECT,
    sengiTokenFile: env.POTLUCK_T3_SENGI_TOKEN_FILE,
    at: env.POTLUCK_T3_DAILY,
    dailyProvider: env.POTLUCK_T3_DAILY_PROVIDER ?? "potluck",
    state: env.POTLUCK_T3_STATE ?? join(env.T3CODE_HOME || join(homedir(), ".t3"), "potluck-check"),
  };
}

export function availableProviders(config) {
  const providers = config.ownedOnly && !config.owned ? [] : ["potluck"];
  if (!config.ownedOnly && config.sengiProject && config.sengiTokenFile) providers.push("sengi");
  if (config.image) providers.push("docker");
  if (!config.ownedOnly && config.boatKeyFile) providers.push("boat");
  return providers;
}

export function scheduledProvider(config) {
  const id = config.dailyProvider;
  if (!["potluck", "sengi"].includes(id) || !availableProviders(config).includes(id))
    throw new Error("Daily checks require Potluck or a configured Sengi project");
  return id;
}

export async function pin(repo, expected) {
  if (!repo || !isAbsolute(repo))
    throw new Error("Set POTLUCK_T3_REPO to an absolute checkout path");
  const { stdout } = await exec(
    "git",
    ["--no-replace-objects", "rev-parse", "--verify", "HEAD^{commit}"],
    { cwd: repo },
  );
  const sha = stdout.trim();
  if (expected !== undefined && sha !== expected)
    throw new Error("The checkout changed. Review the new commit before running it.");
  return sha;
}

export function receipt(raw, commit, code) {
  const r = JSON.parse(raw);
  if (
    r.state !== "exited" ||
    r.commit !== commit ||
    r.released !== true ||
    r.kept !== false ||
    !Number.isInteger(r.exit) ||
    r.exit < 0 ||
    r.exit > 255 ||
    r.exit !== code
  ) {
    throw new Error(
      "Potluck could not verify the checkout, test exit and release. Check potluck sandbox ls.",
    );
  }
  return r.exit;
}

async function runPotluck({ repo, commit, script, signal }) {
  const args = [
    "run",
    "--json",
    "--os",
    "linux",
    "--ref",
    commit,
    "--wait",
    "0",
    "--timeout",
    "2m",
    "--",
    "sh",
    "./" + script,
  ];
  const child = spawn("potluck", args, {
    env: { ...process.env, GIT_NO_REPLACE_OBJECTS: "1" },
    cwd: repo,
    stdio: ["ignore", "pipe", "pipe"],
  });
  // Let potluck handle SIGINT and release its lease before reporting cancellation.
  const cancel = () => child.kill("SIGINT");
  signal.addEventListener("abort", cancel, { once: true });
  let raw = "",
    output = "";
  child.stdout.setEncoding("utf8").on("data", (chunk) => {
    raw = (raw + chunk).slice(-65536);
  });
  child.stderr.setEncoding("utf8").on("data", (chunk) => {
    output = (output + chunk).slice(-4096);
  });
  try {
    const code = await new Promise((resolve, reject) => {
      child.once("error", reject);
      child.once("close", resolve);
    });
    signal.throwIfAborted();
    return { exit: receipt(raw, commit, code), output };
  } finally {
    signal.removeEventListener("abort", cancel);
  }
}

export async function check(config) {
  const {
    provider,
    repo,
    script,
    image,
    boatKeyFile,
    sengiProject,
    sengiTokenFile,
    state,
    commit,
    runId,
    signal,
  } = config;
  if (config.ownedOnly && !availableProviders(config).includes(provider))
    throw new Error("Provider blocked by the owned-only budget");
  if (!["docker", "potluck", "boat", "sengi"].includes(provider))
    throw new Error("Unknown provider");
  if (provider === "sengi" && (!sengiProject || !sengiTokenFile))
    throw new Error("Set POTLUCK_T3_SENGI_PROJECT and POTLUCK_T3_SENGI_TOKEN_FILE to enable Sengi");
  if (provider === "boat" && !boatKeyFile)
    throw new Error("Set POTLUCK_T3_BOAT_KEY_FILE to enable Boat");
  if (provider === "docker" && !image)
    throw new Error("Set POTLUCK_T3_DOCKER_IMAGE to enable Docker");
  if (
    !/^(?:[0-9a-f]{40}|[0-9a-f]{64})$/.test(commit) ||
    !runId ||
    !repo ||
    !isAbsolute(repo) ||
    !isAbsolute(state) ||
    !script ||
    !/^[a-zA-Z0-9_./-]+$/.test(script) ||
    isAbsolute(script) ||
    script.split("/").includes("..")
  ) {
    throw new Error(
      "Expected a pinned commit, run id, absolute checkout and state paths, and a relative script",
    );
  }
  const size = selectedSize(config, provider, config.size);
  const marker = createHash("sha256").update(runId).digest("hex").slice(0, 24);
  // T3 run IDs can repeat in different homes. Use independent provider request
  // identifiers and persist them before making a single remote call.
  const boatAttempt = provider === "boat" ? randomBytes(12).toString("hex") : undefined;
  const sengiAttempt = provider === "sengi" ? randomBytes(12).toString("hex") : undefined;
  // A crash can leave a job running before T3 journals the result. Refuse a
  // replay of that run rather than starting (and possibly billing) a second job.
  await mkdir(state, { recursive: true, mode: 0o700 });
  signal?.throwIfAborted();
  const timeout = AbortSignal.timeout(provider === "sengi" ? 900000 : 180000);
  const abort = signal ? AbortSignal.any([signal, timeout]) : timeout;
  let run = runPotluck;
  let cleanup = "Sandbox released";
  if (provider === "sengi") {
    run = (await import("./sengi.mjs")).runSengi;
    cleanup = "VM released";
  } else if (provider === "boat") {
    run = (await import("./boat.mjs")).runBoat;
    cleanup = "Sandbox deleted";
  } else if (provider === "docker") {
    run = (await import("./docker.mjs")).runDocker;
    cleanup = "Container removed";
  }
  const { exit, output, minutes, elapsed, pool } = await whileRunning(
    config,
    abort,
    async (signal) => {
      signal.throwIfAborted();
      try {
        await writeFile(
          join(state, marker),
          JSON.stringify({ runId, provider, size, commit, boatAttempt, sengiAttempt }),
          {
            flag: "wx",
            mode: 0o600,
          },
        );
      } catch (err) {
        if (err.code !== "EEXIST") throw err;
        throw new Error(
          "Already attempted this run. Verify cleanup before starting with a new key.",
        );
      }
      const pool = provider === "potluck" ? await poolIdentity(config) : undefined;
      signal.throwIfAborted();
      const start = performance.now();
      const result = await run({
        repo,
        commit,
        script,
        id: sengiAttempt ?? boatAttempt ?? marker,
        state,
        sengiProject,
        sengiTokenFile,
        image,
        size,
        boatKeyFile,
        signal,
      });
      return { ...result, pool, elapsed: (performance.now() - start) / 1000 };
    },
  );
  // Cleanup may have outlived cancellation. A zero exit alone is not a success.
  abort.throwIfAborted();
  if (exit === 0)
    await remember({ ...config, poolIdentity: pool, size }, provider, commit, elapsed).catch(
      () => {},
    );
  const used = config.batch && output.match(/^Batch runtime: (\d+\.\d+)s$/m)?.[1];
  return {
    elapsed: elapsed.toFixed(1) + "s",
    budget:
      (used ? used + "s of 120s script limit" : "120s script limit") +
      (config.ownedOnly ? " · $0.00 external cap" : ""),
    cost: fee(config, provider, minutes),
    status: exit === 0 ? "Tests passed" : "Tests failed",
    provider,
    size,
    sizeLabel: sizeLabel(provider, size),
    commit,
    exit,
    cleanup,
    output: stripVTControlCharacters(output).trim().slice(-4096),
  };
}
