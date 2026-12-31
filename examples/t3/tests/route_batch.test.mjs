import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

function python(t, ...args) {
  const home = mkdtempSync(join(tmpdir(), "potluck-routes-"));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  return execFileSync("python3", ["-B", "-s", ...args], {
    cwd: fileURLToPath(new URL("../fixture", import.meta.url)),
    env: { HOME: home, PATH: process.env.PATH },
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
  }).trim();
}

test("a small route batch reproduces the same stops, mileage and ordering", (t) => {
  assert.equal(
    python(t, "route_batch.py", "--routes", "12"),
    "PASS | 12 routes optimized | 96 jobs | 192 stops | 1,644 -> 853 deadhead miles | " +
      "sha256=2fd0a5f4dba7fd910c1241e30df60e5a6b6a36f157a01f71c3562f7b9de186ee",
  );
});

test("the planner matches exhaustive search, counting both ends of the shift", (t) => {
  python(
    t,
    "-c",
    `
from itertools import permutations
from route_batch import DEPOT, optimize, route

def miles(moves, order):
    pickups = [moves[i][0] for i in order] + [DEPOT]
    drops = [DEPOT] + [moves[i][1] for i in order]
    return sum(abs(a - b) for start, end in zip(drops, pickups) for a, b in zip(start, end))

for number in range(6):
    moves = route(number)[:6]
    order = optimize(moves)
    jobs = list(range(len(moves)))
    assert sorted(order) == jobs
    assert miles(moves, order) == min(miles(moves, candidate) for candidate in permutations(jobs))
`,
  );
});

test("keeping all jobs in their original order fails the full batch before PASS", (t) => {
  assert.throws(
    () =>
      python(
        t,
        "-c",
        `
import route_batch as batch
batch.optimize = lambda moves: list(range(len(moves)))
batch.run(batch.BATCH_SIZE)
`,
      ),
    (error) => {
      assert.match(error.stderr, /route batch digest mismatch/);
      assert.equal(error.stdout, "");
      return true;
    },
  );
});

test("invalid route counts cannot produce a passing summary", (t) => {
  for (const count of ["0", "10001"]) {
    assert.throws(() => python(t, "route_batch.py", "--routes", count), /--routes must be/);
  }
});
