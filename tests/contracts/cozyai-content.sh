#!/bin/sh
# Read-only contract check: overlay a test into a supplied cozyai checkout.
set -eu
repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cozyai_dir=$(CDPATH= cd -- "${1:?usage: cozyai-content.sh /path/to/cozyai}" && pwd)
test_dir=$(mktemp -d "${TMPDIR:-/tmp}/aep-content-contract.XXXXXX")
trap 'rm -rf "$test_dir"' EXIT HUP INT TERM
export AEP_CONTENT_CONTRACT_FIXTURE="$test_dir/request.json"
GOFLAGS=-p=2 nice -n 10 go -C "$repo_root" test ./internal/changeapi -run '^TestContentAccessWireContract$' -count=1
python3 - "$cozyai_dir" "$repo_root" "$test_dir" <<'PY'
import json, pathlib, sys
upstream, repo, temporary = map(pathlib.Path, sys.argv[1:])
(temporary / 'overlay.json').write_text(json.dumps({'Replace': {
    str(upstream / 'internal/guardrails/aep_contract_test.go'):
    str(repo / 'tests/contracts/upstream_content_test.go.txt')
}}))
PY
GOFLAGS=-p=2 nice -n 10 go -C "$cozyai_dir" test -overlay="$test_dir/overlay.json" ./internal/guardrails -run '^TestAEPContentContract$' -count=1
