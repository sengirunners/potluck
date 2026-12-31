import { supportedSizes } from "./sizes.mjs";
import { execFile, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { promisify } from "node:util";

const exec = promisify(execFile);

// A cancelled client can leave Docker running the container. Only touch this
// attempt's container, even if another invocation already owns the same name.
// Pin a local daemon for launch and cleanup even if the active context changes.
async function localDaemon(signal) {
  const env = { ...process.env };
  const endpoint =
    !env.DOCKER_CONTEXT && env.DOCKER_HOST
      ? env.DOCKER_HOST
      : (
          await exec("docker", ["context", "inspect", "--format", "{{.Endpoints.docker.Host}}"], {
            signal,
            timeout: 5000,
          })
        ).stdout.trim();
  if (!endpoint.startsWith("unix:///")) throw new Error("Docker must use a local Unix socket");
  delete env.DOCKER_CONTEXT;
  env.DOCKER_HOST = endpoint;
  return env;
}

async function cleanup(owner, env) {
  const docker = async (...args) =>
    (await exec("docker", args, { env, timeout: 10_000, killSignal: "SIGKILL" })).stdout.trim();
  const find = () => docker("ps", "-aq", "--no-trunc", "--filter", `label=${owner}`);
  const cid = await find();
  if (!cid) return;
  if (!/^[0-9a-f]{64}$/.test(cid)) throw new Error("Ambiguous Docker cleanup target");
  // --rm can win the race. Confirm absence even if rm reported an error.
  await docker("rm", "-fv", cid).catch(() => {});
  if (await find()) throw new Error(`Docker did not remove ${cid}`);
}

function run(args, archive, signal, env) {
  return new Promise((resolve, reject) => {
    const child = spawn("docker", args, { env, signal, killSignal: "SIGKILL" });
    let tail = Buffer.alloc(0);
    let failure;
    const drain = (data) => {
      tail = Buffer.concat([tail, data]).subarray(-4096);
    };
    child.stdout.on("data", drain);
    child.stderr.on("data", drain);
    child.on("error", (err) => {
      failure = err;
    });
    child.stdin.on("error", (err) => {
      failure ??= err;
    });
    // Wait for the CLI to close before looking for a leftover container.
    child.on("close", (exit) => {
      // Invalid UTF-8 or a partial character at the cutoff must not expand
      // the returned text beyond the byte limit.
      const output = tail.toString("utf8").replaceAll("\uFFFD", "?");
      if (signal.aborted) reject(signal.reason);
      else if (exit === null || [125, 126, 127].includes(exit)) {
        reject(new Error(`Docker could not run the script (${exit}): ${output}`));
      } else if (failure) reject(failure);
      else resolve({ exit, output });
    });
    child.stdin.end(archive);
  });
}

export async function runDocker({ repo, commit, script, id, image, signal, size = "1cpu" }) {
  if (!supportedSizes("docker").includes(size)) throw new Error("Unknown Docker size");
  // Finish the archive before starting the container. A failed or oversized
  // archive must never run a partial checkout.
  const { stdout } = await exec(
    "git",
    ["--no-replace-objects", "archive", "--format=tar", commit],
    {
      cwd: repo,
      encoding: "buffer",
      signal,
      maxBuffer: 32 * 1024 * 1024,
    },
  );
  signal.throwIfAborted();
  const env = await localDaemon(signal);
  const owner = `potluck.t3.attempt=${randomUUID()}`;
  const args = [
    "run",
    "--pull=never",
    "--rm",
    "--interactive",
    "--name",
    `potluck-t3-${id}`,
    "--label",
    owner,
    "--network=none",
    size === "2cpu" ? "--cpus=2" : "--cpus=1",
    "--memory=512m",
    "--memory-swap=512m",
    "--pids-limit=128",
    "--read-only",
    "--cap-drop=ALL",
    "--security-opt=no-new-privileges",
    "--user=65534:65534",
    "--tmpfs=/tmp:rw,nosuid,nodev,size=128m,mode=1777",
    "--workdir=/tmp",
    "--env=HOME=/tmp",
    "--log-driver=none",
    "--no-healthcheck",
    "--entrypoint=/usr/bin/timeout",
    // Suppress proxy credentials injected by Docker's client configuration.
    ...["http", "https", "ftp", "all", "no"].flatMap((key) => [
      `--env=${key}_proxy=`,
      `--env=${key.toUpperCase()}_PROXY=`,
    ]),
    "--",
    image,
    "-k",
    "5s",
    "120s",
    "/bin/sh",
    "-c",
    'mkdir repo && cd repo && tar -xf - || exit 125; exec /bin/sh "./$1"',
    "test",
    script,
  ];
  try {
    return await run(args, stdout, signal, env);
  } finally {
    await cleanup(owner, env);
  }
}
