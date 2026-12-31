import { lstat, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";

// T3 gives up the workflow's one slot as soon as the run is cancelled.
// Hold it locally until the adapter has finished its cleanup attempt.
const slot = (state) => join(state, "provider.active");

export async function hasActiveAdapter(state) {
  try {
    await lstat(slot(state));
    return true;
  } catch (err) {
    if (err.code !== "ENOENT") throw err;
    return false;
  }
}

// Stop through the adapter so it can finish cleanup. Check again on return:
// a short run can finish between polls after T3 has already cancelled it.
export async function whileRunning({ state, runId, isRunning }, abort, run) {
  if (!isRunning) return run(abort);
  const stop = new AbortController();
  const signal = AbortSignal.any([abort, stop.signal]);
  async function verify() {
    signal.throwIfAborted();
    if (!(await isRunning())) stop.abort();
    signal.throwIfAborted();
  }
  async function watch() {
    for (;;) {
      await delay(1000, undefined, { signal });
      await verify();
    }
  }
  const file = slot(state);
  try {
    await writeFile(file, runId, { flag: "wx", mode: 0o600 });
  } catch (err) {
    if (err.code !== "EEXIST") throw err;
    throw new Error("Wait for the previous provider to finish cleanup before resuming.");
  }
  let watcher;
  try {
    await verify();
    watcher = watch().catch((error) => stop.abort(error));
    const result = await run(signal);
    await verify();
    return result;
  } finally {
    stop.abort();
    await watcher;
    await rm(file, { force: true });
  }
}
