import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { join } from "node:path";
import test from "node:test";
import { poolIdentity, poolOffer } from "../lib/capacity.mjs";

async function fixture(t) {
  const root = mkdtempSync("/tmp/slots-");
  const env = { HOME: root, PATH: root, POTLUCK_HOME: root };
  for (const [key, value] of Object.entries(env)) {
    const old = process.env[key];
    process.env[key] = value;
    t.after(() => (old === undefined ? delete process.env[key] : (process.env[key] = old)));
  }
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const status = (pools, options = {}) =>
    writeFileSync(
      join(root, "status"),
      JSON.stringify({ health: { ok: true }, pools, ...options }) + "\n",
    );
  status([{ pool: "demo" }]);
  writeFileSync(
    join(root, "potluck"),
    `#!/bin/sh
[ "$*" = "status --json" ] || exit 1
echo probe >>"$HOME/probes"
IFS= read -r reply < "$HOME/status"
echo "$reply"
`,
    { mode: 0o700 },
  );
  const box = {
    kind: "box",
    describe: { available: true, slots: { os: "linux", total: 1, free: 1 } },
  };
  const data = { targets: [box] };
  const server = createServer((request, response) => {
    assert.equal(request.method, "GET");
    assert.equal(request.url, "/v0/run_targets?describe=1&live=1");
    assert.equal(request.headers["zm-project"], "demo");
    response.end(JSON.stringify(data));
  });
  server.listen(join(root, "potluck.sock"));
  await once(server, "listening");
  t.after(() => server.close());
  const config = { repo: root };
  return { box, data, config, status, read: async () => (await poolOffer(config)).capacity };
}

test("capacity counts reservations before a sandbox starts and excludes stopped disks", async (t) => {
  const { box, read } = await fixture(t);
  assert.equal(await read(), "1 of 1 slots free");
  box.describe.available = false;
  box.describe.slots.free = 0;
  assert.equal(await read(), "0 of 1 slots free");
  box.describe.available = true;
  box.describe.slots.free = 1;
  box.live = ["job"];
  assert.equal(await read(), "0 of 1 slots free");
  box.stopped = ["job"];
  assert.equal(await read(), "1 of 1 slots free");
});

test("capacity fails soft on shared sizes, invalid counts, unavailable hosts and CLI failures", async (t) => {
  const { box, data, read } = await fixture(t);
  data.targets.push(box);
  assert.equal(await read(), "Capacity unknown");
  data.targets.pop();
  box.describe.slots.free = 2;
  assert.equal(await read(), "Capacity unknown");
  box.describe.slots.free = 1;
  box.describe.available = false;
  assert.equal(await read(), "Capacity unknown");
  box.describe.host = { state: "draining" };
  assert.equal(await read(), "Host unavailable");
  process.env.PATH = join(process.env.HOME, "missing");
  assert.equal(await read(), "Capacity unknown");
});

test("one status probe ties capacity and timings to the same pool and daemon home", async (t) => {
  const { config, status } = await fixture(t);
  const offer = await poolOffer(config);
  assert.equal(offer.capacity, "1 of 1 slots free");
  assert.equal(readFileSync(join(config.repo, "probes"), "utf8"), "probe\n");
  assert.ok(offer.poolIdentity);
  assert.equal(await poolIdentity(config), offer.poolIdentity);
  status([{ pool: "demo", machines: ["another"] }], { home: config.repo });
  assert.equal(await poolIdentity(config), offer.poolIdentity);
  status([{ pool: "another" }]);
  assert.notEqual(await poolIdentity(config), offer.poolIdentity);
  status([{ pool: "demo" }], { home: join(config.repo, "other") });
  assert.notEqual(await poolIdentity(config), offer.poolIdentity);
});

test("unhealthy, missing, malformed and ambiguous pools have no identity", async (t) => {
  const { config, status } = await fixture(t);
  status([{ pool: "demo" }], { health: { ok: false } });
  assert.equal(await poolIdentity(config), undefined);
  for (const pools of [
    [],
    [{ pool: "demo" }, { pool: "other" }],
    [{ pool: "demo", error: "unavailable" }],
    [{ pool: 5 }],
    [{ pool: "" }],
  ]) {
    status(pools);
    assert.deepEqual(await poolOffer(config), {
      poolIdentity: undefined,
      capacity: "Capacity unknown",
    });
  }
});
