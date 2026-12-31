import { execFile } from "node:child_process";
import { get } from "node:http";
import { homedir } from "node:os";
import { isAbsolute, join } from "node:path";
import { promisify } from "node:util";

const exec = promisify(execFile);
const unknown = "Capacity unknown";

function targets({ home, pool }, signal) {
  return new Promise((resolve, reject) => {
    const request = get(
      {
        socketPath: join(home, "potluck.sock"),
        path: "/v0/run_targets?describe=1&live=1",
        headers: { "Zm-Project": pool },
        agent: false,
        signal,
      },
      (response) => {
        response.on("error", reject);
        let body = "";
        response.setEncoding("utf8");
        response.on("data", (part) => {
          body += part;
          if (body.length > 1024 * 1024) request.destroy(new Error("Response too large"));
        });
        response.on("end", () => resolve(response.statusCode === 200 ? body : "{}"));
      },
    );
    request.on("error", reject);
  });
}

// A pool slug is local to a daemon home. Ask once per offer so capacity
// and timings refer to the same pool, even when the CLI attaches elsewhere.
async function resolvePool(config, signal) {
  try {
    const { stdout } = await exec("potluck", ["status", "--json"], { cwd: config.repo, signal });
    const {
      health,
      pools,
      home = process.env.POTLUCK_HOME || join(homedir(), ".potluck"),
    } = JSON.parse(stdout);
    if (health?.ok !== true || !Array.isArray(pools) || pools.length !== 1 || !isAbsolute(home))
      return;
    const { pool, error } = pools[0];
    if (error || typeof pool !== "string" || !/^[a-z0-9][a-z0-9._-]{0,62}$/.test(pool)) return;
    return { home, pool, identity: JSON.stringify([home, pool]) };
  } catch {
    return undefined;
  }
}

export async function poolIdentity(config) {
  return (await resolvePool(config, AbortSignal.timeout(2000)))?.identity;
}

export async function poolOffer(config) {
  const signal = AbortSignal.timeout(2000);
  const pool = await resolvePool(config, signal);
  return {
    poolIdentity: pool?.identity,
    capacity: pool ? await ownedCapacity(pool, signal) : unknown,
  };
}

async function ownedCapacity(pool, signal) {
  try {
    const result = JSON.parse(await targets(pool, signal));
    const boxes = result.targets.filter((target) => target.kind === "box");
    // Several sizes may share slots. Never add them up or infer capacity from core counts.
    if (boxes.length !== 1) return unknown;
    const [box] = boxes;
    const { slots, available, host } = box.describe ?? {};
    if (box.error || slots?.os !== "linux") return unknown;
    const { total, free } = slots;
    if (
      !Number.isSafeInteger(total) ||
      total < 1 ||
      !Number.isSafeInteger(free) ||
      free < 0 ||
      free > total
    )
      return unknown;
    if (host?.state && host.state !== "accepting") return "Host unavailable";
    if (free > 0 && available !== true) return unknown;
    // A driver can reserve a slot before the new sandbox appears in live handles.
    const stopped = new Set(box.stopped);
    const active = (box.live ?? []).filter((id) => !stopped.has(id)).length;
    const open = Math.max(0, Math.min(free, total - active));
    return `${open} of ${total} slots free`;
  } catch {
    return unknown;
  }
}
