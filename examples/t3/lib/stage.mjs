// Demo-only delivery. Copy a few regular blobs, never check out or execute code.
import { execFile } from "node:child_process";
import { createHash } from "node:crypto";
import {
  lstat,
  mkdir,
  mkdtemp,
  readFile,
  readdir,
  rename,
  rm,
  symlink,
  writeFile,
} from "node:fs/promises";
import { isAbsolute, join } from "node:path";
import { promisify } from "node:util";

const exec = promisify(execFile);
const required = ["ci/test.sh", "dispatch.py", "route_batch.py", "test_dispatch.py"];

// Match ci/batch.sh in the guest. git archive may transform blobs (export-subst)
// even when the commit id is correct, so compare the bytes before publishing.
function verifyBatch(files, output) {
  const hash = createHash("sha256");
  for (const path of required)
    hash
      .update(path)
      .update("\0")
      .update(createHash("sha256").update(files.get(path).data).digest());
  const evidence =
    typeof output === "string"
      ? output.split(/\r?\n/).filter((line) => line.startsWith("Fixture sha256:"))
      : [];
  if (evidence.length !== 1 || evidence[0] !== "Fixture sha256: " + hash.digest("hex"))
    throw new Error("Missing or mismatched fixture digest from the batch check");
}

async function snapshot(repo, commit) {
  const git = async (...args) =>
    (
      await exec("git", ["--no-replace-objects", ...args], {
        cwd: repo,
        encoding: "buffer",
        maxBuffer: 256 * 1024,
        env: { ...process.env, GIT_ALLOW_PROTOCOL: "", GIT_NO_LAZY_FETCH: "1" },
      })
    ).stdout;
  if ((await git("cat-file", "-t", commit)).toString().trim() !== "commit")
    throw new Error("Expected a preview commit");
  const tree = await git("ls-tree", "-rz", commit, "--", ...required);
  const files = new Map();
  for (const entry of tree.toString().split("\0").filter(Boolean)) {
    const [metadata, path] = entry.split("\t");
    const [mode, type, oid] = metadata.split(" ");
    if (!required.includes(path) || type !== "blob" || !["100644", "100755"].includes(mode))
      throw new Error("Expected only regular preview files");
    files.set(path, {
      data: await git("cat-file", "blob", oid),
      mode: mode === "100755" ? 0o700 : 0o600,
    });
  }
  if (required.some((path) => !files.has(path))) throw new Error("Incomplete dispatch fixture");
  return files;
}

// An earlier attempt might have published this exact release before it could
// switch the pointer. Only reuse it if the file set and contents still match.
async function verifyRelease(dir, files) {
  if (!(await lstat(dir)).isDirectory()) throw new Error("Invalid preview release");
  const entries = await readdir(dir, { recursive: true, withFileTypes: true });
  if (entries.length !== files.size + 1) throw new Error("Unexpected preview contents");
  for (const entry of entries) {
    const path = join(entry.parentPath, entry.name);
    if (entry.isDirectory() && path === join(dir, "ci")) continue;
    const expected = files.get(path.slice(dir.length + 1));
    if (!entry.isFile() || !expected || !(await readFile(path)).equals(expected.data))
      throw new Error("Preview release differs from the pinned commit");
  }
}

export async function stagePreview({ repo, commit, state, output }) {
  if (
    !isAbsolute(repo) ||
    !isAbsolute(state) ||
    typeof commit !== "string" ||
    !/^(?:[a-f0-9]{40}|[a-f0-9]{64})$/.test(commit)
  )
    throw new Error("Expected absolute paths and a pinned preview commit");
  const files = await snapshot(repo, commit);
  verifyBatch(files, output);
  const preview = join(state, "preview");
  const releases = join(preview, "releases");
  const release = join(releases, commit);
  for (const path of [state, preview, releases]) {
    await mkdir(path, { recursive: true, mode: 0o700 });
    if (!(await lstat(path)).isDirectory()) throw new Error("Invalid preview directory");
  }
  const temp = await mkdtemp(join(preview, ".stage-"));
  try {
    const staged = join(temp, "release");
    await mkdir(join(staged, "ci"), { recursive: true, mode: 0o700 });
    for (const [path, { data, mode }] of files)
      await writeFile(join(staged, path), data, { flag: "wx", mode });
    try {
      await rename(staged, release);
    } catch (error) {
      if (!["EEXIST", "ENOTEMPTY"].includes(error.code)) throw error;
      await verifyRelease(release, files);
    }
    await symlink(join("releases", commit), join(temp, "current"), "dir");
    await rename(join(temp, "current"), join(preview, "current"));
  } finally {
    await rm(temp, { recursive: true, force: true });
  }
  return "Local preview · " + commit.slice(0, 8);
}
