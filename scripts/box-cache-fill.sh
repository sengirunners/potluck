#!/bin/sh
# box-cache-fill.sh: fill the owner's cache volume for boxes (potluck-cache; cmd/potluck-driver-tart/README.md,
# "A guarded uplink"). Run it on the lending machine as the user who runs the container CLI; run it again to add
# versions. Boxes made after it get the volume read-only at /opt/potluck-cache. Go modules are not this script's:
# the host fills goproxy/ itself, verified (potluck host shelf fill --go-sum, or boxes' wants; docs/shelf.md),
# with the newest toolchain this script added.
#
#   scripts/box-cache-fill.sh [--cli docker] [--network NAME] [--image IMAGE] [--go VERSION]... [--node VERSION]...
#
#   --go VERSION   a Go toolchain (1.27.5), checked against go.dev's SHA-256, laid out as GitHub's tool cache is
#                  (tools/go/<version>/<x64|arm64>), so actions/setup-go finds it and downloads nothing
#   --node VERSION a Node release (22.24.0), checked against that release's SHASUMS256.txt on nodejs.org, laid out
#                  the same way (tools/node/<version>/<x64|arm64>, bin/node directly under it), so actions/setup-node
#                  finds it and downloads nothing. Every runner box copies it (about 200 MB), and the host needs a
#                  Potluck that does: an older one links it read-only, and npm i -g fails in the box
#   --network NAME the network the fill downloads on (default: the CLI's own). On a machine with a download cap,
#                  name the capped one (potluck-box) so the fill stays under it too; the fill then resolves names
#                  through 1.1.1.1 and 8.8.8.8, as boxes do (the network's filter drops the host's own resolver)
#   --image IMAGE  an image with sh, curl, tar, awk, sha256sum and git (default buildpack-deps:bookworm-scm); run as root
#
# The fill runs in a plain container of yours with the volume writable: it is your own trusted work, not a box.
set -euf
usage() { sed -n '2,22p' "$0" >&2; exit 2; }
refuse() { echo "box-cache-fill.sh: $1" >&2; exit 2; }
cli=docker network= image=buildpack-deps:bookworm-scm gos= nodes=
while [ $# -gt 0 ]; do
  case "$1" in --cli|--network|--image|--go|--node) [ $# -gt 1 ] || refuse "$1 needs a value" ;; esac
  # A version becomes a path the fill writes and deletes, so nothing that could leave its tool's directory passes.
  case "$1" in
    --cli) cli=$2 ;;
    --network) network=$2 ;;
    --image) image=$2 ;;
    --go)
      [ -n "$2" ] || refuse "--go needs a version, such as 1.27.5"
      for v in $2; do
        case $v in [!0-9]*|*[!0-9A-Za-z.-]*) refuse "--go $v: not a Go version, such as 1.27.5 or 1.28rc1" ;; esac
      done
      gos="$gos $2" ;;
    --node)
      case $2 in
        *[!0-9.]*|.*|*.|*..*|*.*.*.*) refuse "--node $2: not a Node version, such as 22.24.0" ;;
        *.*.*) nodes="$nodes $2" ;;
        *) refuse "--node $2: not a full Node version, such as 22.24.0" ;;
      esac ;;
    *) usage ;;
  esac
  shift 2
done
[ -n "$gos$nodes" ] || usage
"$cli" volume inspect potluck-cache >/dev/null 2>&1 || "$cli" volume create potluck-cache >/dev/null
exec "$cli" run --rm --user 0:0 ${network:+--network "$network" --dns 1.1.1.1 --dns 8.8.8.8} --mount type=volume,source=potluck-cache,target=/cache \
  --env "GOS=$gos" --env "NODES=$nodes" --entrypoint sh "$image" -euc '
umask 022
case $(uname -m) in x86_64) goarch=amd64 arch=x64 ;; aarch64|arm64) goarch=arm64 arch=arm64 ;; *) echo "no build for $(uname -m)" >&2; exit 1 ;; esac
# A fill that fails takes what it wrote of that version with it; another arch of the version stays. A killed one
# leaves its .fill-* directory, which no box reads and the next fill of that version removes.
t=
clean() {
  [ -n "$t" ] || return 0
  rm -rf "$t"; [ -e "$d.complete" ] || rm -rf "$d"
  rmdir "${d%/*}" 2>/dev/null || :
}
trap clean EXIT
mkdir -p /cache/tools/go
for v in $GOS; do
  d=/cache/tools/go/$v/$arch
  [ -e "$d.complete" ] && { echo "go $v: cached"; continue; }
  # Extracted on the volume under a name no box reads (.fill-*), renamed into place, and marked complete last:
  # a box started meanwhile sees no <arch>.complete and downloads its own.
  f=go$v.linux-$goarch.tar.gz; t=/cache/tools/go/.fill-$v-$arch
  rm -rf "$t" "$d.complete" "$d"; mkdir -p "$t" "${d%/*}"
  curl --proto =https -fsSL -o "$t/$f" "https://dl.google.com/go/$f"
  echo "$(curl --proto =https -fsSL "https://dl.google.com/go/$f.sha256")  $t/$f" | sha256sum -c - >/dev/null
  tar -xzf "$t/$f" -C "$t"
  chmod -R a+rX "$t/go"; mv "$t/go" "$d"; : >"$d.complete"
  rm -rf "$t"; t=; echo "go $v: added"
done
for v in $NODES; do
  d=/cache/tools/node/$v/$arch
  [ -e "$d.complete" ] && { echo "node $v: cached"; continue; }
  f=node-v$v-linux-$arch.tar.gz; t=/cache/tools/node/.fill-$v-$arch; u=https://nodejs.org/dist/v$v
  rm -rf "$t" "$d.complete" "$d"; mkdir -p "$t" "${d%/*}"
  curl --proto =https -fsSL -o "$t/$f" "$u/$f"
  curl --proto =https -fsSL -o "$t/SHASUMS256.txt" "$u/SHASUMS256.txt"
  sum=$(awk -v f="$f" "\$2 == f { print \$1 }" "$t/SHASUMS256.txt")
  case $sum in
    *[!0-9a-f]*|"") echo "node $v: SHASUMS256.txt has no sum for $f" >&2; exit 1 ;;
  esac
  [ ${#sum} -eq 64 ] || { echo "node $v: bad sum for $f" >&2; exit 1; }
  echo "$sum  $t/$f" | sha256sum -c - >/dev/null || { echo "node $v: $f does not match its sum" >&2; exit 1; }
  mkdir "$t/x"; tar -xzf "$t/$f" -C "$t/x" --strip-components=1
  [ -x "$t/x/bin/node" ] || { echo "node $v: no bin/node in $f" >&2; exit 1; }
  chmod -R a+rX "$t/x"; mv "$t/x" "$d"; : >"$d.complete"
  rm -rf "$t"; t=; echo "node $v: added"
done
chmod -R a+rX /cache/tools
du -sh /cache/tools'
