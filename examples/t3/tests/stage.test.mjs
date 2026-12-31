import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  readlinkSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { stagePreview } from "../lib/stage.mjs";

// Exercise the real guest script with a tiny route job, including Git's
// archive export rules. The full route result is covered by budget.test.mjs.
function batch(cwd) {
  return execFileSync("sh", ["ci/test.sh"], {
    cwd,
    encoding: "utf8",
    stdio: "pipe",
    env: { HOME: process.env.HOME, PATH: process.env.PATH },
  });
}

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), "preview-"));
  t.after(() => rmSync(root, { force: true, recursive: true }));
  for (const [key, value] of Object.entries({
    HOME: root,
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_CONFIG_GLOBAL: "/dev/null",
  })) {
    const old = process.env[key];
    process.env[key] = value;
    t.after(() => {
      if (old === undefined) delete process.env[key];
      else process.env[key] = old;
    });
  }
  const repo = join(root, "repo");
  const state = join(root, "state");
  const current = join(state, "preview", "current");
  const git = (...args) => execFileSync("git", args, { cwd: repo, encoding: "utf8" }).trim();
  mkdirSync(join(repo, "ci"), { recursive: true });
  git("init", "-q");
  const save = () => {
    git("add", "-A");
    git(
      "-c",
      "user.name=Test",
      "-c",
      "user.email=test@example.invalid",
      "commit",
      "-qm",
      "fixture",
    );
    return git("rev-parse", "HEAD");
  };
  writeFileSync(join(repo, "dispatch.py"), "pinned");
  writeFileSync(
    join(repo, "test_dispatch.py"),
    "import unittest\nclass Dispatch(unittest.TestCase):\n    def test_ok(self): pass\n",
  );
  writeFileSync(join(repo, "route_batch.py"), "print('batch')");
  copyFileSync(new URL("../fixture/ci/batch.sh", import.meta.url), join(repo, "ci/test.sh"));
  writeFileSync(join(repo, "secret.txt"), "excluded");
  const first = save();
  const outputs = new Map();
  function check(commit) {
    if (!outputs.has(commit)) {
      const dir = mkdtempSync(join(root, "guest-"));
      const tar = execFileSync("git", ["archive", commit], { cwd: repo });
      execFileSync("tar", ["-xf", "-"], { input: tar, cwd: dir });
      outputs.set(commit, batch(dir));
    }
    return outputs.get(commit);
  }
  const stage = (commit, output = check(commit)) => stagePreview({ repo, state, commit, output });
  return { repo, state, current, stage, save, first, check };
}

test("preview publishes a pinned allowlist, handles duplicate delivery and switches releases", async (t) => {
  const { repo, current, stage, save, first } = fixture(t);
  writeFileSync(join(repo, "dispatch.py"), "second");
  writeFileSync(join(repo, "route_batch.py"), "# batch");
  const second = save();
  writeFileSync(join(repo, "dispatch.py"), "dirty");
  assert.equal(await stage(first), "Local preview · " + first.slice(0, 8));
  assert.equal(readlinkSync(current), "releases/" + first);
  assert.equal(readFileSync(join(current, "dispatch.py"), "utf8"), "pinned");
  assert.equal(existsSync(join(current, "secret.txt")), false);
  assert.equal(readFileSync(join(current, "route_batch.py"), "utf8"), "print('batch')");
  await Promise.all([stage(second), stage(second)]);
  assert.equal(readlinkSync(current), "releases/" + second);
  assert.equal(readFileSync(join(current, "dispatch.py"), "utf8"), "second");
  assert.equal(readFileSync(join(current, "route_batch.py"), "utf8"), "# batch");
});

test("symlinks, missing files and invalid commits leave the active preview alone", async (t) => {
  const { repo, current, stage, save, first } = fixture(t);
  await stage(first);
  await assert.rejects(stage("HEAD", ""), /pinned/);
  rmSync(join(repo, "dispatch.py"));
  await assert.rejects(stage(save(), ""), /Incomplete/);
  symlinkSync("secret.txt", join(repo, "dispatch.py"));
  await assert.rejects(stage(save(), ""), /regular/);
  assert.equal(readlinkSync(current), "releases/" + first);
});

test("a changed release cannot be promoted again", async (t) => {
  const { repo, state, current, stage, save, first } = fixture(t);
  await stage(first);
  writeFileSync(join(current, "dispatch.py"), "changed");
  writeFileSync(join(repo, "dispatch.py"), "next");
  const second = save();
  await stage(second);
  await assert.rejects(stage(first), /differs/);
  assert.equal(readlinkSync(current), "releases/" + second);
  assert.deepEqual(readdirSync(join(state, "preview")).sort(), ["current", "releases"]);
});

test("only a single matching digest can promote a batch, including export-subst", async (t) => {
  const { repo, state, current, stage, save, first, check } = fixture(t);
  const output = check(first);
  assert.match(output, /^Batch runtime: [0-9]+\.[0-9]s\nFixture sha256: [a-f0-9]{64}$/m);
  await assert.rejects(stagePreview({ repo, state, commit: first }), /fixture digest/);
  await assert.rejects(stage(first, output + output), /fixture digest/);
  assert.equal(existsSync(current), false);
  await stage(first, output.replaceAll("\n", "\r\n"));

  writeFileSync(join(repo, "dispatch.py"), "# $Format:%H$");
  writeFileSync(join(repo, ".gitattributes"), "dispatch.py export-subst\n");
  const second = save();
  await assert.rejects(stage(second, output), /fixture digest/);
  await assert.rejects(stage(second), /fixture digest/);
  assert.equal(readlinkSync(current), "releases/" + first);
  assert.deepEqual(readdirSync(join(state, "preview", "releases")), [first]);
});

test("guest declines digest evidence for links, failed checks and files changed during tests", (t) => {
  const { repo } = fixture(t);
  const fails = (message) =>
    assert.throws(
      () => batch(repo),
      (error) => {
        assert.doesNotMatch(error.stdout, /Fixture sha256:/);
        assert.match(error.stderr, message);
        return true;
      },
    );
  writeFileSync(join(repo, "route_batch.py"), "raise SystemExit('failed job')");
  fails(/failed job/);
  writeFileSync(join(repo, "route_batch.py"), "open('dispatch.py', 'w').close()");
  fails(/changed during batch/);
  rmSync(join(repo, "dispatch.py"));
  symlinkSync("secret.txt", join(repo, "dispatch.py"));
  fails(/regular fixture file/);
});
