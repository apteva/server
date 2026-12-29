#!/usr/bin/env bash
# Build the pinned agsys CLI with the Apteva adapter from this branch.
# Only the two adapter sources are overlaid. The checkout is read-only.
set -euo pipefail
src=$(cd "${1:?path to an exported agent-system-spec ee869a0}" && pwd)
out=$(realpath -m "${2:?output binary}")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cp "$src"/runtimes/apteva/{driver,apteva}.go "$tmp/"
python3 - "$tmp" "$(dirname "$0")/adapter.sha256" <<'PYTHON'
import hashlib,sys
from pathlib import Path
for line in Path(sys.argv[2]).read_text().splitlines():
    digest,name=line.split()
    if hashlib.sha256((Path(sys.argv[1])/name).read_bytes()).hexdigest()!=digest:
        sys.exit("Expected the Apteva adapter from agent-system-spec ee869a0")
PYTHON
git -C "$tmp" apply --no-index --unidiff-zero < "$(dirname "$0")/adapter.patch"
python3 - "$src" "$tmp" <<'PY'
from pathlib import Path
import json,sys
src,tmp=map(Path,sys.argv[1:])
files={str(src/"runtimes/apteva"/name):str(tmp/name) for name in ("driver.go","apteva.go")}
(tmp/"overlay.json").write_text(json.dumps({"Replace":files}))
PY
cd "$src"
GOWORK=off go build -mod=readonly -overlay="$tmp/overlay.json" -o "$out" ./cmd/agsys
