import { execFile } from "node:child_process";
import { createHash, randomUUID } from "node:crypto";
import { constants } from "node:fs";
import { mkdir, open, rename, rm, writeFile } from "node:fs/promises";
import { isAbsolute, join } from "node:path";
import { promisify } from "node:util";

const exec = promisify(execFile);
const maxRuns = 30;
const maxAge = 30 * 24 * 60 * 60 * 1000;

// Compare revisions only when the pinned script is the same regular file.
// Never inspect working-tree bytes or follow a symlink to infer its contents.
async function scriptVersion({ repo, script }, commit) {
  if (isAbsolute(repo) && /^(?:[a-f0-9]{40}|[a-f0-9]{64})$/.test(commit)) {
    try {
      const { stdout } = await exec(
        "git",
        ["--no-replace-objects", "--literal-pathspecs", "ls-tree", "-z", commit, "--", script],
        {
          cwd: repo,
          timeout: 2000,
          maxBuffer: 8192,
          env: { ...process.env, GIT_ALLOW_PROTOCOL: "", GIT_NO_LAZY_FETCH: "1" },
        },
      );
      const [entry, path] = stdout.split("\t");
      if (/^100(?:644|755) blob [a-f0-9]+$/.test(entry) && path === script + "\0") return entry;
    } catch {
      // A missing object or an unavailable Git can still give an exact-commit match.
    }
  }
  return "commit " + commit;
}

async function history(config, provider, commit) {
  if (
    provider === "potluck" &&
    (typeof config.poolIdentity !== "string" || !config.poolIdentity.trim())
  )
    return;
  const key = createHash("sha256")
    .update(
      JSON.stringify([
        config.repo,
        config.script,
        await scriptVersion(config, commit),
        Boolean(config.batch),
        provider === "potluck" ? [provider, config.poolIdentity] : provider,
        config.size,
        provider === "docker" ? config.image : undefined,
        provider === "sengi" ? config.sengiProject : undefined,
      ]),
    )
    .digest("hex");
  return join(config.state, key + ".timings");
}

const valid = (seconds) => Number.isFinite(seconds) && seconds > 0;

async function recent(path) {
  let file;
  try {
    file = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    const stat = await file.stat();
    if (!stat.isFile() || stat.size > 4096) return [];
    const samples = JSON.parse(await file.readFile("utf8"));
    if (!Array.isArray(samples)) return [];
    const now = Date.now();
    return samples
      .filter(
        (s) =>
          Array.isArray(s) &&
          s.length === 2 &&
          Number.isSafeInteger(s[0]) &&
          s[0] <= now &&
          s[0] >= now - maxAge &&
          valid(s[1]),
      )
      .slice(-maxRuns);
  } catch {
    return [];
  } finally {
    await file?.close();
  }
}

// Only successful runs reach this point. The workflow serializes writers.
// Publish timestamp/duration pairs together so a picker never reads a partial update.
export async function recordTiming(config, provider, commit, seconds) {
  if (!valid(seconds)) return;
  const path = await history(config, provider, commit);
  if (!path) return;
  const samples = await recent(path);
  samples.push([Date.now(), seconds]);
  await mkdir(config.state, { recursive: true, mode: 0o700 });
  const tmp = path + "." + randomUUID();
  try {
    await writeFile(tmp, JSON.stringify(samples.slice(-maxRuns)), { flag: "wx", mode: 0o600 });
    await rename(tmp, path);
  } finally {
    await rm(tmp, { force: true });
  }
}

export async function estimate(config, provider, commit) {
  const path = await history(config, provider, commit);
  if (!path) return { count: 0 };
  const samples = await recent(path);
  const count = samples.length;
  if (!count) return { count };
  const last = samples.at(-1)[1];
  if (count < 3) return { count, last };
  const sorted = samples.map((s) => s[1]).sort((a, b) => a - b);
  const rank = (percent) => sorted[Math.ceil((percent * count) / 100) - 1];
  return { count, last, low: rank(10), high: rank(90) };
}
