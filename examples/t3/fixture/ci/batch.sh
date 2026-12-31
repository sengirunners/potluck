#!/bin/sh
set -eu
exec python3 -B - <<'PY'
from hashlib import sha256
from pathlib import Path
from time import monotonic
from subprocess import run
import sys

# Match lib/stage.mjs: each path, a NUL and its fixed-width binary SHA-256.
def fixture_digest():
    digest = sha256()
    for name in ("ci/test.sh", "dispatch.py", "route_batch.py", "test_dispatch.py"):
        path = Path(name)
        if path.parent.is_symlink() or path.is_symlink() or not path.is_file():
            sys.exit(f"Expected a regular fixture file: {name}")
        digest.update(name.encode("ascii") + b"\0" + sha256(path.read_bytes()).digest())
    return digest.hexdigest()


before = fixture_digest()
start = monotonic()
for args in (["-m", "unittest", "-v"], ["route_batch.py"]):
    result = run([sys.executable, "-B", *args])
    if result.returncode:
        sys.exit(1)
elapsed = monotonic() - start
if fixture_digest() != before:
    sys.exit("Fixture changed during batch")
print(f"Batch runtime: {elapsed:.1f}s")
print(f"Fixture sha256: {before}")
PY
