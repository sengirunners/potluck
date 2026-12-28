# Public sync

Potluck has two repositories:

- `sengirunners/potluck-private`: where the work happens. Branches, pull requests, history and the release
  environment's original setup live here.
- `sengirunners/potluck`: the public repository. Each snapshot copies one private main commit's tree into a
  public commit made and signed off by the project identity `Sengi, Inc. <ops@sengi.run>`.

Only snapshots cross from private to public. The public commits have public parents. Private history carries
personal addresses, so never push private commits, branches, tags or pull request refs to the public repository.

## When

Sync once per release. **Staging makes the snapshot public.** The first push puts a new candidate on
`release-staging` for public CI. Only a push to public `main` starts the release workflow that publishes
the signed release for `install.sh` and `potluck upgrade`.

## How

Use a clean clone of the private repository with `origin` pointing at `potluck-private`. You need Git,
gitleaks, Python 3, write access to the public repository and an authenticated GitHub CLI (`gh`) that can
read public check runs. Pin the private commit once so both steps use the same snapshot even if private
main advances.

```sh
git fetch origin
candidate=$(git rev-parse origin/main)
git switch --detach "$candidate"
scripts/public-sync.sh "$candidate"
```

The dry run scans the tree and prints a change summary without pushing (no summary while the private-name check
fails, because it lists paths). Review the gitleaks and private-name output and the full changed file list before staging. For a long diff, run `git diff --name-status <public-main-sha> <candidate-sha>`
with the two public commit IDs printed by the dry run. Stop if you see a real secret, a person's address,
a private repository's name or a machine's name. Fix it on private main first and start again with the
corrected commit.

Test fixtures and public keys can trigger findings. `--push` refuses any hit outside `.gitleaks-reviewed` at
the repository root. Each entry records the reviewed hit and a hash of its value (`<file:rule:line> <sha256>`,
printed by the refusal). A changed value or moved line needs fresh review. Review changes to that file as
carefully as code.

### Private names

`--push` also refuses a tree that carries a name of one of our machines, repositories or people, in a file's
contents or in a path. The list of names is `private-names.txt` on the branch `public-sync-names` of the private
repository. It is never on `main`, because the whole tree of `main` goes over. The script fetches it at every run,
so there is nothing to set up on a machine. It refuses when the branch or file cannot be read, the list has no
entry, or a line cannot be used.

One entry a line. Blank lines and lines starting with `#` are ignored. A comment goes on its own line: an entry
with ` #` in it is refused.

- A plain entry is literal text, matched in any letter case as a whole word: `build-box-7` is found in
  `ssh Build-Box-7.local`, not in `build-box-70`. Letters, digits and `_` are parts of a word.
- `re:` starts a Python regular expression, also matched in any letter case (`(?-i:...)` to match case). It gets
  no word boundaries of its own; write `\b`. Write `re:` in lower case.

Each line is also read with backslash escapes, `%XX` and ANSI colour sequences taken as spaces, and a file that may
hold UTF-16 is read that way too.

The private-name lines of the output name an entry by its line number in the list and show a folder or file name
with a match in it as `***`. The hold lines and gitleaks hits print paths as they are, so read output before pasting.
Do not put the names themselves in an issue, a pull request, a commit message or anywhere else in this repository.

To add a name, commit to the list's branch without switching your checkout:

```sh
git fetch origin public-sync-names
git show FETCH_HEAD:private-names.txt > /tmp/private-names.txt   # then edit it
blob=$(git hash-object -w /tmp/private-names.txt)
tree=$(printf '100644 blob %s\tprivate-names.txt\n' "$blob" | git mktree)
git push origin "$(git commit-tree "$tree" -p FETCH_HEAD -m 'Add a private name'):refs/heads/public-sync-names"
```

For the first list, leave out the first two commands and `-p FETCH_HEAD`.

A mention that is meant to be public goes in `.names-reviewed` at the repository root, on the private main: one
`<file> <sha256 of the whole line>` a line, exactly as the refusal prints it. A changed line needs fresh review; a
moved one does not. The entry allows every name on that line. `.names-reviewed` is published and scanned too, so
it holds no name, and a hit in it cannot be allowed. Its hashes are public, and for a short line one can be guessed
by trying likely names, even after the line is gone. Neither can a path with a name in it, or a line in such a
file: rename the file. Review changes to `.names-reviewed` as carefully as code.

### Stage the candidate

```sh
scripts/public-sync.sh "$candidate" --push
```

For a new tree this first run advances only the public `release-staging` branch. Record the public commit SHA.
Wait for the public repository's GitHub Actions `go` check on that exact SHA to succeed. A green private build
or a check on another commit does not qualify. If the check is queued, check runner access below. If it fails,
fix the cause on private main and stage a corrected snapshot.

A staged snapshot is public. If a name is added to the list after staging and the staged tree carries it, treat the
name as published: do not promote that snapshot. A corrected one stacks on top of it, so the name stays in public
history. Where that is not acceptable, stop and ask an owner before staging again: taking it out means lifting the
branch rules to move `release-staging` back to public `main`, and asking GitHub Support to drop the old commit.
Clones made in the meantime keep it, so also rename or retire whatever the name points to.

### Promote the checked commit

Run the same command again with the **same pinned private SHA**.

```sh
scripts/public-sync.sh "$candidate" --push
```

The script checks for a single completed, successful GitHub Actions `go` run on the staged commit and verifies
that staging still points at that SHA. It then fast-forwards public `main` to the identical commit. If the tree
was already staged, even your first `--push` can promote it. Keep `release-staging` in place.
Never open a public release PR, force-push or use an admin bypass. Verify that public `main` contains the
checked SHA and that the release workflow publishes the intended version.

If ci failed on public `main` and you re-ran it to green, nothing releases that commit by itself: the release
workflow waits only for the push's own run, then releases the newest main that was green at the time. Start it by
hand with `gh workflow run release.yml -R sengirunners/potluck --ref main`.

### Concurrent releases

The script fetches private main and checks that the script running matches the one in the selected commit.
An old checkout might lack this check, so always fetch and switch first. Both staging and promotion must
pass the hold, scan and private-name checks.

A later private main snapshot can supersede a staged candidate only if it descends from the private commit
represented by that candidate. The new public snapshot advances `release-staging` by fast-forward and needs
its own successful check. Superseded snapshots remain in public history. If another release advances either
branch, fetch again and compare the snapshots. Never move either branch backwards or promote an older tree
over a newer one.

## Holds: a security fix reaches our machines first

A published fix shows where the flaw was. So a fix for anything in `SECURITY.md`'s scope (a guest reaching the
host, the network or another guest; a secret reaching the wrong place; a VM outliving its lease; a forged handle)
is installed on every machine we run for other people before it is published.

- The pull request that makes the fix also adds a file under `public-hold/` at the top of the repository, named
  for the fix, saying in a line or two what must be installed where. One file per fix: a later fix gets its own
  file, never a line in an existing one, because removing a file releases everything it stood for.
- `scripts/public-sync.sh --push` refuses while the commit being published, or the private main, carries a hold.
  Any file under `public-hold/` is a hold, a README too. So is any path with `public-hold` in it under another
  spelling (`Public_Hold`, `publichold`, a folder elsewhere in the tree), so a misnamed hold still holds.
  The whole tree goes over in a sync, so one hold stops every release; install the fix soon.
- Install from the private main: build the programs from that commit and put them on the machines. A public
  release cannot be the way they get it.
- When the fix is on those machines, a pull request removes the hold file and says where the fix was installed.
  The next sync publishes everything. No hold file goes over, because the script never publishes a commit that
  carries one.

The script cannot tell that a fix needed a hold and did not get one. That is for the fix's author and reviewer.
It also cannot stop a checkout whose script is from before holds existed.

The hold is for machines we run for other people. People who run Potluck on their own machines get the fix from
the release, so publish as soon as the hold is off.

## Outside contributions

A pull request on the public repository is reviewed there. To take it, apply its diff to the private repository as
a private pull request (credit the author in the commit message with `Co-authored-by:`), merge it, and close the
public pull request with a link to the release that carries it. Never merge on the public repository: its main would
then differ from the private tree and the next sync would undo the change.

## Settings the public repository keeps

- Actions: approval required for fork pull request runs from all outside collaborators; default workflow token
  read-only.
- Private vulnerability reporting on (`SECURITY.md`).
- Public `main` requires the GitHub Actions `go` check.
- A branch creation ruleset blocks creation of every branch except `refs/heads/release-staging`.
  Separate all-branch rules still forbid deletion and force pushes and enforce project identity on **every**
  branch, including `release-staging`. Exclude the staging branch only from the creation restriction.
- Environment `potluck-release`, deploying from main only, holding the secret `POTLUCK_RELEASE_KEY`.
- Environment `potluck-apple`, deploying from main only, holding Apple's signing keys once they are set up
  ([release-keys.md](release-keys.md#apples-signing-keys)).
- Tag rulesets: "tags only from the release workflow" refuses creating, moving or deleting any tag but
  `refs/tags/potluck-main-*` and `refs/tags/mcp-bundle-v*` (the MCP bundle's releases, `mcp-registry/README.md`);
  "only project-identity commits" holds those tags to the project identity's commits.
- The `go` job in `ci.yml` runs on pushes to `release-staging` and `main`, on the Sengi label
  `sengi-standard-8-ubuntu-2404`. The release workflow runs on pushes to `main` only. Runners selected by
  `vars.RELEASE_RUNNER` or the Sengi labels `sengi-standard-*` must accept
  this repository, or the required `go` check stays queued and no release is made. A self-hosted runner group serves it only when the group lists it by name. Fork pull requests run
  on GitHub-hosted runners.
