import { execFile } from "node:child_process";
import { createHash } from "node:crypto";
import { constants } from "node:fs";
import { open, realpath } from "node:fs/promises";
import { isAbsolute, sep } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { supportedSizes } from "./sizes.mjs";

const exec = promisify(execFile);

async function readKey(path, repo) {
  if (!path || !isAbsolute(path) || (await realpath(path)).startsWith((await realpath(repo)) + sep))
    throw new Error("Use an absolute Boat key path outside the checkout");
  const file = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const stat = await file.stat();
    if (!stat.isFile() || stat.uid !== process.getuid() || stat.mode & 0o077 || stat.size > 4096)
      throw new Error("Use a private Boat key file owned by the server user (chmod 600)");
    const key = (await file.readFile("utf8")).trim();
    if (!/^(boat|box)_[!-~]+$/.test(key)) throw new Error("Invalid Boat API key file");
    return key;
  } finally {
    await file.close();
  }
}

// Keep redirects, provider error bodies and transport errors out of the workflow.
// Neither allocation nor command delivery is retried after an ambiguous response.
function api(key) {
  return async (method, path, status, signal, headers, body) => {
    signal.throwIfAborted();
    let response, result;
    try {
      response = await fetch("https://boat.dev/api/v1" + path, {
        method,
        redirect: "error",
        signal,
        headers: { Authorization: "Bearer " + key, "Content-Type": "application/json", ...headers },
        body: JSON.stringify(body),
      });
      if (response.status === status) result = await response.json();
      else await response.body?.cancel();
    } catch {
      signal.throwIfAborted();
      throw new Error(`Boat ${method} ${path} did not return a valid response`);
    }
    if (result?.ok !== true)
      throw new Error(`Boat ${method} ${path} failed (HTTP ${response.status})`);
    return result;
  };
}

async function create(request, id, size) {
  try {
    // If cancelled during create, still collect the ID for deletion.
    const result = await request(
      "POST",
      "/sandboxes",
      202,
      AbortSignal.timeout(30_000),
      { "Idempotency-Key": "potluck-t3-" + id },
      {
        type: size,
        ttlSeconds: 300,
        labels: { "potluck-t3": id },
        visibility: "private",
        noEnv: true,
        snapshots: false,
        monitoring: false,
        network: { mode: "deny", inbound: "boat-only", inboundAllow: [] },
      },
    );
    const box = result.sandbox;
    if (
      result.type !== "sandbox.created" ||
      typeof box?.id !== "string" ||
      !/^bx_[23456789abcdefghjkmnpqrstuvwxyz]{8}$/.test(box.id) ||
      (box.labels && box.labels["potluck-t3"] !== id)
    )
      throw new Error("Boat did not confirm the sandbox identity");
    return box;
  } catch (error) {
    throw new Error(`${error.message}. Check Boat for label potluck-t3=${id} before retrying.`);
  }
}

// Some responses omit the machine type. Never run on a conflicting receipt.
function checkSize(sandbox, size) {
  if (sandbox.type !== undefined && sandbox.type !== size)
    throw new Error("Boat returned a different machine size");
}

async function ready(request, box, size, signal) {
  for (;;) {
    const { sandbox } = await request("GET", "/sandboxes/" + box, 200, signal);
    if (sandbox?.id !== box) throw new Error("Boat returned a different sandbox");
    checkSize(sandbox, size);
    if (["ready", "running", "idle"].includes(sandbox.state)) {
      // A ready sandbox need not embed the policy. Ask for direct access
      // exceptions explicitly before sending the committed archive.
      const { type, network: net } = await request(
        "GET",
        "/sandboxes/" + box + "/network?include=inboundAllow",
        200,
        signal,
      );
      if (
        sandbox.visibility === "shared" ||
        sandbox.monitoring ||
        sandbox.snapshots ||
        sandbox.holdsCreatorLogins ||
        type !== "network.info" ||
        net?.mode !== "deny" ||
        !Array.isArray(net.inboundAllow) ||
        net.inboundAllow.length !== 0 ||
        net.inbound !== "boat-only" ||
        net.apiBound === false
      )
        throw new Error("Boat did not confirm sandbox restrictions");
      if (net.status === "enforced") return;
      if (net.status !== "pending") throw new Error("Boat did not enforce the network policy");
    } else if (!["init", "provisioning", "provisioned", "cloning"].includes(sandbox.state)) {
      throw new Error("Boat sandbox did not start");
    }
    await delay(500, undefined, { signal });
  }
}

async function remove(request, box) {
  // DELETE accepts an operation. Only that operation's completion proves cleanup.
  const signal = AbortSignal.timeout(30_000);
  let id;
  try {
    let { operation } = await request("DELETE", "/sandboxes/" + box, 202, signal, {
      "X-Ascii-Confirm-Delete": box,
    });
    if (typeof operation?.id !== "string" || !/^bdop_[a-f0-9]{32}$/.test(operation.id))
      throw new Error("Invalid deletion ID");
    id = operation.id;
    for (;;) {
      if (operation?.id !== id || operation.kind !== "sandbox" || operation.targetId !== box)
        throw new Error("Wrong deletion target");
      if (operation.status === "completed") return;
      if (!["pending", "processing"].includes(operation.status))
        throw new Error("Deletion blocked");
      await delay(500, undefined, { signal });
      ({ operation } = await request("GET", "/deletion-operations/" + id, 200, signal));
    }
  } catch (error) {
    throw new Error(
      `Boat deletion unconfirmed for ${box}${id ? " (" + id + ")" : ""}. ${error.message}`,
    );
  }
}

// The API accepts 5 MB of text on stdin. Send a complete, pinned Git archive
// and verify its bytes before extracting it. The application sees a clean env.
export async function runBoat({
  repo,
  commit,
  script,
  id,
  signal,
  boatKeyFile,
  size = supportedSizes("boat")[0],
}) {
  if (!supportedSizes("boat").includes(size)) throw new Error("Invalid Boat machine size");
  if (
    typeof id !== "string" ||
    !/^[a-f0-9]{24}$/.test(id) ||
    typeof commit !== "string" ||
    !/^(?:[a-f0-9]{40}|[a-f0-9]{64})$/.test(commit) ||
    typeof script !== "string" ||
    !/^[a-zA-Z0-9_./-]+$/.test(script) ||
    isAbsolute(script) ||
    script.split("/").includes("..")
  )
    throw new Error("Invalid Boat attempt, commit or test script");
  signal.throwIfAborted();
  const key = await readKey(boatKeyFile, repo);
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
  if (stdout.includes(key) || script.includes(key))
    throw new Error("Boat API key found in the committed archive or script path");
  const digest = createHash("sha256").update(stdout).digest("hex");
  const command =
    [
      'dir=$(mktemp -d) && cd "$dir" && base64 -d > repo.tar',
      `echo '${digest}  repo.tar' | sha256sum -c --status -`,
      "mkdir repo && tar -xf repo.tar -C repo && cd repo",
      `test -f "./${script}" || exit 125`,
    ].join(" && ") +
    `; exec env -i HOME="$dir" PATH=/usr/local/bin:/usr/bin:/bin /bin/sh "./${script}"`;

  signal.throwIfAborted();
  const request = api(key);
  const sandbox = await create(request, id, size);
  const box = sandbox.id;
  try {
    checkSize(sandbox, size);
    await ready(request, box, size, AbortSignal.any([signal, AbortSignal.timeout(30_000)]));
    const result = await request(
      "POST",
      "/sandboxes/" + box + "/commands",
      200,
      signal,
      {},
      {
        command,
        stdin: stdout.toString("base64"),
        timeoutSeconds: 120,
      },
    );
    const { exitCode: exit, stdout: out, stderr: err } = result;
    if (
      result.type !== "command.finished" ||
      result.timedOut !== false ||
      result.signal != null ||
      result.oomKilled ||
      !Number.isInteger(exit) ||
      exit < 0 ||
      exit > 255 ||
      [125, 126, 127].includes(exit) ||
      result.success !== (exit === 0) ||
      typeof out !== "string" ||
      typeof err !== "string"
    )
      throw new Error(
        "Boat did not confirm a normal test exit. Check setup, time and memory limits.",
      );
    return { exit, output: (out + err).replaceAll(key, "[redacted]").slice(-4096) };
  } finally {
    await remove(request, box);
    signal.throwIfAborted();
  }
}
