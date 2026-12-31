#!/usr/bin/env bash
# Copies one commit of this (private) repository to the public repository as one new commit on its main,
# by the project identity. Only that commit's tree goes over, exactly (git commit-tree on the private tree object,
# parented on the last public snapshot): no history, branches, tags or pull request refs.
# docs/public-sync.md says when and how to run it.
#
# usage: scripts/public-sync.sh <commit> [--push]
# Without --push it makes the commit, scans the tree and prints what changed, and pushes nothing.
# It refuses a tree that carries a name on the private list: private-names.txt on the branch public-sync-names of
# the private origin, never in a published tree (docs/public-sync.md, "Private names").
# It pushes nothing while a hold is on (a file under public-hold/: a security fix not yet on our machines).
# Needs git, gitleaks, python3, gh and write access. Run --push again after staging CI passes.
set -euo pipefail

PUBLIC="https://github.com/sengirunners/potluck.git"
NAME="Sengi, Inc."
EMAIL="ops@sengi.run"

commit="${1:?usage: scripts/public-sync.sh <commit> [--push]}"
push="${2:-}"
command -v gitleaks >/dev/null || { echo "public-sync: gitleaks is not installed" >&2; exit 1; }
command -v python3 >/dev/null || { echo "public-sync: python3 is not installed" >&2; exit 1; }
self="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
# Paths below are read from the top of the repository, wherever the script was started.
cd "$(git rev-parse --show-toplevel)"
# The private main as it is now, not as this clone last saw it: the hold below is looked for there too.
git fetch --quiet --no-tags origin main || { echo "public-sync: cannot fetch origin main" >&2; exit 1; }
sha="$(git rev-parse --verify "$commit^{commit}")"
git rev-parse --verify --quiet origin/main >/dev/null || { echo "public-sync: no origin/main (git fetch origin)" >&2; exit 1; }
git merge-base --is-ancestor "$sha" origin/main || { echo "public-sync: $sha is not on origin/main" >&2; exit 1; }

# The script that runs is the one in the commit being published. A checkout that is behind that commit would
# otherwise publish with older rules. (A checkout from before this check was written cannot be stopped here.)
if [ "$(git rev-parse --verify --quiet "$sha:scripts/public-sync.sh")" != "$(git hash-object "$self")" ]; then
	echo "public-sync: $self is not the scripts/public-sync.sh of $sha; run it from a checkout of that commit" >&2
	exit 1
fi

# A hold: a file under public-hold/ names a security fix that is not yet installed on the machines we run for
# other people. Publishing shows where the flaw was, and the whole tree goes over, so nothing is pushed while one
# is there (docs/public-sync.md, "Holds"). It is looked for in the commit being published and on origin/main, so
# a commit that has the fix and not yet its hold is refused too. Any path with "public-hold" in it counts, in any
# letter case and with a dash, underscore, dot, space or nothing between the words, so a misnamed hold still
# holds. A tree that cannot be read counts as held. (-z: git quotes unusual file names otherwise.)
files="$(git ls-tree -r -z --name-only --full-tree "$sha" | tr '\0' '\n')" || { echo "public-sync: cannot read $sha for holds" >&2; exit 1; }
main_files="$(git ls-tree -r -z --name-only --full-tree origin/main | tr '\0' '\n')" || { echo "public-sync: cannot read origin/main for holds" >&2; exit 1; }
held="$(printf '%s\n%s\n' "$files" "$main_files" | { grep -i -E 'public[-_. ]?hold' || [ $? -eq 1 ]; } | sort -u)" ||
	{ echo "public-sync: cannot search for holds" >&2; exit 1; }
if [ -n "$held" ]; then
	printf '%s\n' "$held" | sed 's/^/public-sync: held by /' >&2
	if [ "$push" = "--push" ]; then
		echo "public-sync: not pushed: install the fix on our machines, remove its hold on the private main, then sync again" >&2
		exit 1
	fi
fi

git fetch --quiet --no-tags "$PUBLIC" main
public_main="$(git rev-parse FETCH_HEAD)"
if [ "$(git rev-parse "$sha^{tree}")" = "$(git rev-parse "$public_main^{tree}")" ]; then
	echo "public-sync: the public main already has this tree"
	exit 0
fi
# The whole tree goes over, so publishing a commit older than the one the public main already carries would undo
# everything merged in between. Go on only when the public main's tree is the tree of one of this commit's own
# ancestors (the public main is behind it); otherwise name the newer private commit and stop.
public_tree="$(git rev-parse "$public_main^{tree}")"
if ! git log --format=%T "$sha" | grep -x "$public_tree" >/dev/null; then
	newer="$(git log --format='%H %T' origin/main | awk -v t="$public_tree" '$2 == t && !n { print $1; n = 1 }')"
	if [ -n "$newer" ]; then
		echo "public-sync: the public main already carries private $newer, which $sha does not contain; publishing $sha would undo it. Publish origin/main (or a commit that contains $newer) instead." >&2
	else
		echo "public-sync: the public main's tree is no private main commit's tree (a change made on the public repository?); a sync would replace it. Bring that change to the private main first (docs/public-sync.md)." >&2
	fi
	exit 1
fi

# Scan exactly the tree that will go over. Read every hit by hand: test fixtures and public keys are expected; a
# real secret, a person's address, a private repository or a machine name is not.
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/tree" "$work/none"
# The folder is written from the git objects of the commit, as the private-name check below reads them: git archive
# leaves out export-ignore paths and rewrites export-subst files, and a checkout applies eol and filter attributes,
# but the commit goes over as it is. A symlink is written as a file holding its target, so the scan reads what is
# published and never leaves the folder. A submodule entry is named, with nothing in it to scan (only its commit id
# goes over). Anything that cannot be written stops the script.
python3 -I - "$sha" "$work/tree" <<'PY' || { echo "public-sync: cannot write the tree of $sha for gitleaks" >&2; exit 1; }
import os, subprocess, sys

def main(commit, root):
    git = ["git", "--no-replace-objects"]
    listing = subprocess.run(git + ["ls-tree", "-r", "-z", "--full-tree", commit], check=True, stdout=subprocess.PIPE).stdout
    batch = subprocess.Popen(git + ["cat-file", "--batch"], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    for record in listing.split(b"\0"):
        if not record:
            continue
        meta, path = record.split(b"\t", 1)
        mode, kind, oid = meta.split()
        name = ascii(os.fsdecode(path))
        # git refuses such paths itself; here they could leave the folder or be skipped by the scan.
        if any(part in (b"", b".", b"..") or part.lower() == b".git" for part in path.split(b"/")):
            raise ValueError("unsafe path %s" % name)
        if mode == b"160000" and kind == b"commit":
            print("public-sync: submodule %s at %s: only its commit id goes over; gitleaks scans nothing in it"
                  % (name, oid.decode()), file=sys.stderr)
            continue
        if kind != b"blob" or mode not in (b"100644", b"100755", b"120000"):
            raise ValueError("%s has mode %s" % (name, mode.decode()))
        batch.stdin.write(oid + b"\n")
        batch.stdin.flush()
        header = batch.stdout.readline().split()
        if len(header) != 3 or header[0] != oid or header[1] != b"blob":
            raise ValueError("cannot read %s" % name)
        size = int(header[2])
        data = batch.stdout.read(size + 1)
        if len(data) != size + 1 or data[-1:] != b"\n":
            raise ValueError("short read of %s" % name)
        target = os.path.join(root, path)
        os.makedirs(os.path.dirname(target), exist_ok=True)
        # No symlink is ever written, so no folder above this one is a link; a name met twice (two spellings of
        # one name on a file system that ignores letter case) is refused.
        try:
            fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        except OSError as err:
            raise ValueError("cannot write %s (%s)" % (name, type(err).__name__))
        with os.fdopen(fd, "wb") as f:
            f.write(data[:-1])
    batch.stdin.close()
    if batch.wait() != 0:
        raise ValueError("git cat-file failed")

try:
    main(sys.argv[1], os.fsencode(sys.argv[2]))
except Exception as err:
    print("public-sync: %s" % (err if isinstance(err, ValueError) else type(err).__name__), file=sys.stderr)
    sys.exit(1)
PY
# Every hit is checked against .gitleaks-reviewed at the top of the published tree: one line per hit that was
# read and allowed (a fixture or a public value), "<file:rule:line> <sha256 of the matched secret>". The hash pins
# the reviewed value, so a real secret later put on a listed line is a new hit. Any other hit refuses --push.
status=0
(cd "$work/tree" && gitleaks detect --no-git --no-banner -s . -i "$work/none" -f json -r "$work/leaks.json") || status=$?
[ "$status" -le 1 ] || { echo "public-sync: gitleaks failed (exit $status)" >&2; exit 1; }
unreviewed=0
if [ "$status" -eq 1 ]; then
	python3 -I - "$work/leaks.json" "$work/tree/.gitleaks-reviewed" <<'PY' || unreviewed=$?
import hashlib, json, sys
report, reviewed_path = sys.argv[1], sys.argv[2]
reviewed = set()
try:
    with open(reviewed_path) as f:
        for line in f:
            line = line.strip()
            if line and not line.startswith("#"):
                reviewed.add(tuple(line.split()[:2]))
except FileNotFoundError:
    pass
bad = 0
for hit in json.load(open(report)):
    key = (hit["Fingerprint"], hashlib.sha256(hit["Secret"].encode()).hexdigest())
    if key not in reviewed:
        bad += 1
        print("public-sync: unreviewed gitleaks hit: %s %s" % key, file=sys.stderr)
sys.exit(1 if bad else 0)
PY
fi
if [ "$unreviewed" -ne 0 ]; then
	echo "public-sync: gitleaks found hits not in .gitleaks-reviewed (above). Read each: remove a real secret, or add a reviewed fixture's line (as printed) to .gitleaks-reviewed on the private main." >&2
	if [ "$push" = "--push" ]; then
		echo "public-sync: refusing --push while gitleaks has unreviewed hits" >&2
		exit 1
	fi
fi

# Our own machines', repositories' and people's names. The list cannot be in the tree (the whole tree goes over),
# so it is read from a branch of the private origin, as it is now. The names are read from the git objects of the
# commit, so every file and path that goes over is read. This check's own lines name a list entry by its line number
# and never print the name; the hold and gitleaks lines above print paths as they are. Anything that stops the check
# counts as a failed check.
names_failed=0
if git fetch --quiet --no-tags origin refs/heads/public-sync-names && git cat-file blob FETCH_HEAD:private-names.txt >"$work/names"; then
	status=0
	python3 -I - "$work/names" "$sha" <<'PY' || status=$?
import hashlib, re, subprocess, sys

LIST = "private-names.txt"
REVIEWED = ".names-reviewed"
# An escape ends in a letter or digit, which would hide the start of a name written straight after it.
ESCAPES = re.compile(r"(?:\x1b|\\(?:x1[bB]|033|u001[bB]|e))\[[0-9;?]*[A-Za-z]|\\(?:x[0-9a-fA-F]{2}|u[0-9a-fA-F]{4}|[abfnrtv0])|%[0-9a-fA-F]{2}")

def say(text):
    print("public-sync: " + text, file=sys.stderr)

def refuse(text):
    say(text)
    sys.exit(3)

def git(*args, **kw):
    return subprocess.run(["git", "--no-replace-objects", *args], check=True, stdout=subprocess.PIPE, **kw).stdout

def entries(path):
    try:
        text = open(path, "rb").read().decode("utf-8-sig")
    except UnicodeDecodeError:
        refuse(LIST + " is not UTF-8")
    out = []
    for number, line in enumerate(text.split("\n"), 1):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        # A comment cut off the end of an entry could cut a regular expression short.
        if re.search(r"\s#", line):
            refuse("%s line %d has ' #': a comment goes on its own line" % (LIST, number))
        if line[:3].lower() == "re:" and not line.startswith("re:"):
            refuse("%s line %d: write re: in lower case" % (LIST, number))
        if line.startswith("re:"):
            source = line[3:]
        else:
            source = r"(?<!\w)" + re.escape(line) + r"(?!\w)"
        # The error text would quote the entry, so only its line is named.
        try:
            pattern = re.compile(source, re.IGNORECASE)
        except Exception:
            refuse("%s line %d is not a valid regular expression" % (LIST, number))
        if not source or pattern.search(""):
            refuse("%s line %d matches the empty string" % (LIST, number))
        out.append((number, pattern))
    if not out:
        refuse(LIST + " lists nothing")
    return out

def found(text, names):
    plain = ESCAPES.sub(" ", text)
    return [n for n, pattern in names if pattern.search(text) or pattern.search(plain)]

def shown(path, names):
    masked = "/".join("***" if found(part, names) else part for part in path.split("/"))
    # A match across a slash is in no one part.
    return "***" if found(masked, names) else masked

# A file's lines as (number, text, the bytes a reviewed entry hashes). A file with a NUL or a byte order mark may
# hold UTF-16, so it is read that way too, in both byte orders.
def lines(blob):
    for number, line in enumerate(blob.split(b"\n"), 1):
        line = line.rstrip(b"\r")
        yield number, line.decode("utf-8", "replace"), line
    if b"\0" in blob or blob[:2] in (b"\xff\xfe", b"\xfe\xff"):
        for encoding in ("utf-16-le", "utf-16-be"):
            for number, line in enumerate(blob.decode(encoding, "replace").split("\n"), 1):
                line = line.rstrip("\r")
                yield number, line, line.encode("utf-8", "replace")

def main(list_path, commit):
    names = entries(list_path)
    files = []
    for record in git("ls-tree", "-r", "-z", "--full-tree", commit).split(b"\0"):
        if record:
            meta, path = record.split(b"\t", 1)
            _, kind, oid = meta.split()
            files.append((path.decode("utf-8", "replace"), kind, oid))
    # One process for every blob; a submodule entry has a path and nothing to read.
    wanted = [oid for _, kind, oid in files if kind == b"blob"]
    stream = git("cat-file", "--batch", input=b"".join(oid + b"\n" for oid in wanted))
    blobs, at = {}, 0
    for oid in wanted:
        end = stream.index(b"\n", at)
        size = int(stream[at:end].split()[2])
        blobs[oid] = stream[end + 1:end + 1 + size]
        at = end + size + 2

    reviewed = set()
    for path, kind, oid in files:
        if path == REVIEWED and kind == b"blob":
            for line in blobs[oid].decode("utf-8", "replace").split("\n"):
                line = line.strip()
                if line and not line.startswith("#"):
                    reviewed.add(tuple(line.rsplit(None, 1)))

    bad = 0
    for path, kind, oid in files:
        in_path = found(path, names)
        label = shown(path, names)
        for n in in_path:
            bad += 1
            say("private name in a path: %s (%s line %d); rename it" % (label, LIST, n))
        for number, text, line in lines(blobs.get(oid, b"")):
            hits = found(text, names)
            if not hits:
                continue
            digest = hashlib.sha256(line).hexdigest()
            # A path with a name in it, and the reviewed file itself, cannot be allowed: the entry is published.
            allowable = not in_path and path != REVIEWED
            if allowable and (path, digest) in reviewed:
                continue
            for n in hits:
                bad += 1
                say("private name at %s:%d (%s line %d)" % (label, number, LIST, n))
            if allowable:
                say("  if the mention is meant to be public, its %s line is: %s %s" % (REVIEWED, path, digest))
    if bad:
        refuse("%d unreviewed private-name hit(s) (above)" % bad)

try:
    main(*sys.argv[1:])
except Exception as err:
    say("the private-name scan failed (%s)" % type(err).__name__)
    sys.exit(1)
PY
	case "$status" in
	0) ;;
	3) names_failed=1 ;;
	*) echo "public-sync: the private-name check failed (exit $status)" >&2; exit 1 ;;
	esac
else
	names_failed=1
	cat >&2 <<'HELP'
public-sync: cannot read private-names.txt on the branch public-sync-names of origin. If there is no such branch,
write the list to a file outside the repository (one name a line; docs/public-sync.md, "Private names"), then:
  blob=$(git hash-object -w /path/to/private-names.txt)
  tree=$(printf '100644 blob %s\tprivate-names.txt\n' "$blob" | git mktree)
  git push origin "$(git commit-tree "$tree" -m 'The names a public sync refuses'):refs/heads/public-sync-names"
HELP
fi
if [ "$names_failed" -ne 0 ] && [ "$push" = "--push" ]; then
	echo "public-sync: refusing --push while the private-name check does not pass" >&2
	exit 1
fi

# Staging is append-only. Accept only a linear sequence of public snapshots
# whose trees are represented in this private commit's history.
identity="$NAME <$EMAIL>"
message="$(printf 'Potluck: sync from the private main\n\nSigned-off-by: %s' "$identity")"
stage=refs/heads/release-staging
parent=$public_main
staged="$(git ls-remote --heads "$PUBLIC" "$stage")"
if [ -n "$staged" ]; then
	git fetch --quiet --no-tags "$PUBLIC" "$stage"
	parent="$(git rev-parse FETCH_HEAD)"
	git merge-base --is-ancestor "$public_main" "$parent" || {
		echo "public-sync: staging has diverged from public main" >&2
		exit 1
	}
	git log --format=%T "$sha" >"$work/trees"
	git rev-list "$public_main..$parent" >"$work/candidates"
	while read -r candidate; do
		if [ "$(git show -s --no-notes --format='%an <%ae>|%cn <%ce>|%B' "$candidate")" != "$identity|$identity|$message" ] ||
			[ "$(git show -s --format='%P' "$candidate" | wc -w | tr -d ' ')" != 1 ] ||
			! grep -Fxq "$(git rev-parse "$candidate^{tree}")" "$work/trees"; then
			echo "public-sync: unexpected staging history or newer private tree at $candidate" >&2
			exit 1
		fi
	done <"$work/candidates"
fi

if [ "$(git rev-parse "$parent^{tree}")" = "$(git rev-parse "$sha^{tree}")" ]; then
	new=$parent
else
	new="$(printf '%s\n' "$message" |
		GIT_AUTHOR_NAME="$NAME" GIT_AUTHOR_EMAIL="$EMAIL" GIT_COMMITTER_NAME="$NAME" GIT_COMMITTER_EMAIL="$EMAIL" \
			git -c commit.gpgsign=false commit-tree "$sha^{tree}" -p "$parent")"
fi
# The change summary lists paths, so it is left out while a name may be in one.
if [ "$names_failed" -eq 0 ]; then
	git diff --stat "$public_main" "$new" >"$work/.stat"
	sed -n 1,40p "$work/.stat"
fi
echo "public-sync: commit $new (tree of $sha) on public main $public_main"
if [ "$push" = "--push" ]; then
	if [ "$new" != "$parent" ]; then
		git push --quiet --no-verify --no-follow-tags "$PUBLIC" "$new:$stage"
		echo "public-sync: staged $new; rerun with $sha --push after public CI passes"
		exit 0
	fi
	# Never rely on a maintainer's ability to push through a required check.
	result="$(gh api --hostname github.com "repos/sengirunners/potluck/commits/$new/check-runs?check_name=go&filter=latest" \
		--jq "[.check_runs[] | select(.app.slug == \"github-actions\" and .name == \"go\" and .head_sha == \"$new\")] | if length == 1 and .[0].status == \"completed\" then .[0].conclusion else \"unready\" end")"
	if [ "$result" != success ]; then
		echo "public-sync: public go check for $new has not passed ($result)" >&2
		exit 1
	fi
	[ "$(git ls-remote --heads "$PUBLIC" "$stage" | cut -f1)" = "$new" ] || {
		echo "public-sync: staging changed during verification" >&2
		exit 1
	}
	git push --quiet --no-verify --no-follow-tags "$PUBLIC" "$new:refs/heads/main"
	echo "public-sync: pushed $new to $PUBLIC main"
elif [ -n "$held" ] || [ "$names_failed" -ne 0 ]; then
	if [ "$names_failed" -ne 0 ]; then
		echo "public-sync: not pushed, and --push would refuse: the private-name check does not pass (above)" >&2
	fi
	if [ -n "$held" ]; then
		printf '%s\n' "$held" | sed 's/^/public-sync: not pushed, and --push would refuse: held by /' >&2
	fi
else
	echo "public-sync: not pushed (pass --push)"
fi
