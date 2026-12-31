// Sengi Jobs runs one Bash script per fresh VM. Never send a job twice:
// Sengi only deduplicates names while a job is unfinished.
import { execFile } from "node:child_process";
import { createHash } from "node:crypto";
import { constants } from "node:fs";
import { open, realpath, writeFile } from "node:fs/promises";
import { isAbsolute, join, sep } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { gzipSync } from "node:zlib";
import { supportedSizes } from "./sizes.mjs";

const exec = promisify(execFile);
const projectId = /^pj[0-9a-hj-km-np-tv-z]{24}$/;
const jobId = /^sj[0-9a-hj-km-np-tv-z]{24}$/;
const limits = { max_seconds: 120, queue_timeout_seconds: 60 };
const active = new Set(["queued", "starting", "running"]);
const terminal = new Set(["succeeded", "failed", "expired", "error", "timed_out", "cancelled"]);

async function readToken(path, repo) {
  if (!path || !isAbsolute(path) || (await realpath(path)).startsWith((await realpath(repo)) + sep))
    throw new Error("Use an absolute Sengi token path outside the checkout");
  const file = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const stat = await file.stat();
    if (!stat.isFile() || stat.uid !== process.getuid() || stat.mode & 0o077 || stat.size > 4096)
      throw new Error("Use a private Sengi token file owned by the server user (chmod 600)");
    const token = (await file.readFile("utf8")).trim();
    if (!/^pat-ak[0-9a-hj-km-np-tv-z]{24}-[A-Za-z0-9]{32}$/.test(token))
      throw new Error("Use a personal access token restricted to Sengi jobs");
    return token;
  } finally {
    await file.close();
  }
}

// The script can outlive its VM. Send the committed files in the encrypted
// environment, which Sengi erases at job completion. Limit both wire and disk size.
async function payload(repo, commit, script, token, signal) {
  const { stdout } = await exec(
    "git",
    ["--no-replace-objects", "archive", "--format=tar", commit],
    {
      cwd: repo,
      encoding: "buffer",
      signal,
      maxBuffer: 3 * 1024 * 1024,
    },
  );
  if (stdout.includes(token) || script.includes(token))
    throw new Error("Sengi token found in checkout");
  const archive = gzipSync(stdout);
  const env = {
    POTLUCK_ARCHIVE: archive.toString("base64"),
    POTLUCK_DIGEST: createHash("sha256").update(archive).digest("hex"),
  };
  if (Buffer.byteLength(JSON.stringify(env)) > 32 * 1024)
    throw new Error("Committed source exceeds the Sengi Jobs 32 KiB environment limit");
  const command =
    [
      "dir=$(mktemp -d)",
      'cd "$dir"',
      'printf %s "$POTLUCK_ARCHIVE" | base64 -d > source.tar.gz',
      "unset POTLUCK_ARCHIVE",
      'printf "%s  source.tar.gz\\n" "$POTLUCK_DIGEST" | sha256sum -c --status -',
      "mkdir repo",
      "tar -xzf source.tar.gz -C repo",
      "cd repo",
      'test -f "./' + script + '"',
    ].join(" && ") +
    ' || exit 125\nexec env -i HOME="$dir" PATH=/usr/local/bin:/usr/bin:/bin /bin/sh "./' +
    script +
    '"';
  if (Buffer.byteLength(command) > 64 * 1024) throw new Error("Sengi script exceeds 64 KiB");
  return { script: command, env };
}

// Neither error bodies nor transport errors belong in T3 logs.
function client(project, token) {
  const url = "https://api.sengi.run/project/" + project + "/job";
  return async (method, path, signal, input) => {
    signal.throwIfAborted();
    let status;
    try {
      const headers = { Authorization: "Bearer " + token, Accept: "application/json" };
      if (input) headers["Content-Type"] = "application/json";
      const response = await fetch(url + path, {
        method,
        redirect: "error",
        headers,
        signal: AbortSignal.any([signal, AbortSignal.timeout(20_000)]),
        body: JSON.stringify(input),
      });
      status = response.status;
      if (status === 200) return await response.json();
      await response.body?.cancel();
    } catch {
      signal.throwIfAborted();
    }
    throw new Error("Sengi Jobs " + method + " failed" + (status ? " (HTTP " + status + ")" : ""));
  };
}

function matches(job, { name, size }) {
  return (
    typeof job?.id === "string" &&
    jobId.test(job.id) &&
    job.name === name &&
    job.size === size &&
    Object.entries(limits).every(([key, value]) => job[key] === value)
  );
}

async function create(request, input) {
  const { name } = input;
  try {
    // Even on cancellation, wait for the response so we know which job to stop.
    const job = await request("POST", "", AbortSignal.timeout(20_000), input);
    if (!matches(job, input)) throw new Error("Sengi did not confirm the job identity");
    return job;
  } catch (error) {
    // Names are reusable. A list match can help an operator, but cannot prove
    // ownership or justify cancelling or accepting another job's result.
    const page = await request("GET", "?page_size=100", AbortSignal.timeout(10_000)).catch(
      () => null,
    );
    const candidates = Array.isArray(page?.items)
      ? page.items.filter((j) => matches(j, input))
      : [];
    const hint = candidates.length === 1 ? " (possible job " + candidates[0].id + ")" : "";
    throw new Error(error.message + ". Check Sengi for " + name + hint + " before retrying.");
  }
}

function validTime(value) {
  return (
    typeof value === "string" &&
    /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(value) &&
    Number.isFinite(Date.parse(value))
  );
}

function started(job) {
  return validTime(job.started_at) && Date.parse(job.started_at) <= Date.parse(job.finished_at);
}

function validExit(code) {
  return Number.isInteger(code) && code >= 0 && code <= 255;
}

async function waitForCleanup(request, first, signal) {
  const { id } = first;
  let job = first;
  for (;;) {
    signal.throwIfAborted();
    if (!matches(job, first) || job.id !== id) throw new Error("Unexpected Sengi job");
    if (terminal.has(job.state)) {
      if (
        validTime(job.vm_destroyed_at) &&
        validTime(job.finished_at) &&
        Date.parse(job.vm_destroyed_at) >= Date.parse(job.finished_at)
      )
        return job;
      if (job.vm_destroyed_at !== null || !validTime(job.finished_at))
        throw new Error("Sengi did not confirm VM cleanup");
    } else if (!active.has(job.state) || job.vm_destroyed_at != null) {
      throw new Error("Unexpected Sengi job state");
    }
    if (job !== first) await delay(1000, undefined, { signal });
    job = await request("GET", "/" + id, signal);
  }
}

export async function runSengi({
  repo,
  commit,
  script,
  id,
  state,
  signal,
  sengiTokenFile,
  sengiProject,
  size = supportedSizes("sengi")[0],
}) {
  if (!supportedSizes("sengi").includes(size)) throw new Error("Invalid Sengi machine size");
  if (
    typeof sengiProject !== "string" ||
    !projectId.test(sengiProject) ||
    typeof id !== "string" ||
    !/^[0-9a-f]{24}$/.test(id) ||
    (state !== undefined && (typeof state !== "string" || !isAbsolute(state))) ||
    typeof commit !== "string" ||
    !/^(?:[0-9a-f]{40}|[0-9a-f]{64})$/.test(commit) ||
    typeof script !== "string" ||
    !/^[a-zA-Z0-9_./-]+$/.test(script) ||
    isAbsolute(script) ||
    script.split("/").includes("..") ||
    !isAbsolute(repo)
  )
    throw new Error("Invalid Sengi project, attempt, state path, commit or test script");
  signal.throwIfAborted();
  const token = await readToken(sengiTokenFile, repo);
  const input = {
    name: "potluck-t3-" + id,
    size,
    ...limits,
    ...(await payload(repo, commit, script, token, signal)),
  };
  signal.throwIfAborted();
  const request = client(sengiProject, token);
  const first = await create(request, input);
  const path = "/" + first.id;
  // Defer local errors until teardown. A failed write must never lead back to
  // create, interrupt cleanup or replace the caller's cancellation.
  let recordFailed = false;
  async function record(kind, fields) {
    if (state === undefined) return;
    try {
      const file = join(state, first.name + "." + kind + ".json");
      await writeFile(file, JSON.stringify({ id: first.id, ...fields }), {
        flag: "wx",
        mode: 0o600,
      });
    } catch {
      recordFailed = true;
    }
  }
  await record("job");
  let job;
  try {
    job = await waitForCleanup(request, first, signal);
  } catch (error) {
    // A cancelled or disconnected client must not abandon the VM. An already
    // finished job accepts cancel as a no-op. Never cancel an unconfirmed ID.
    const cleanup = AbortSignal.timeout(120_000);
    try {
      await request("POST", path + "/cancel", cleanup).catch(() => {});
      job = await waitForCleanup(request, first, cleanup);
    } catch {
      throw new Error(
        "Sengi cleanup unconfirmed for " + first.id + ". Check the job before retrying.",
      );
    }
    throw error;
  } finally {
    // A command that finished before cancellation keeps its actual result.
    if (job)
      await record("cleanup", {
        state: job.state,
        exit_code: validExit(job.exit_code) ? job.exit_code : null,
        started_at: started(job) ? job.started_at : null,
        finished_at: job.finished_at,
        vm_destroyed_at: job.vm_destroyed_at,
      });
  }
  signal.throwIfAborted();
  const exit = job.exit_code;
  if (
    !started(job) ||
    !validExit(exit) ||
    [125, 126, 127].includes(exit) ||
    job.state !== (exit === 0 ? "succeeded" : "failed")
  )
    throw new Error(
      "Sengi job " + job.id + " ended as " + job.state + " without a verified test exit",
    );
  if (recordFailed)
    throw new Error("Could not save Sengi receipts for " + first.id + ". Check before retrying.");
  const logs = await request("GET", path + "/logs", signal);
  signal.throwIfAborted();
  if (logs?.id !== job.id || typeof logs.log !== "string")
    throw new Error("Sengi did not confirm job output for " + job.id);
  return {
    exit,
    ...(Number.isInteger(job.billed_minutes) ? { minutes: job.billed_minutes } : {}),
    output: logs.log.replaceAll(token, "[redacted]").slice(-4096),
  };
}
