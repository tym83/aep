#!/bin/sh
# Run in CI or the workshop builder; never run Go checks on the Mac.
set -eu
repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cozyai_dir=$(CDPATH= cd -- "${1:?usage: cozyai-orgpolicy.sh /path/to/cozyai}" && pwd)
test_dir=$(mktemp -d)
trap 'rm -rf "$test_dir"' EXIT HUP INT TERM
export AEP_ORGANIZATION_POLICY_FIXTURE="$test_dir/policy.json"
go -C "$repo_root" test ./internal/operator -run '^TestAIOrganizationPolicyWireContract$' -count=1
python3 - "$cozyai_dir" "$repo_root" "$test_dir" <<'PY'
import json, pathlib, sys
upstream, repo, temporary = map(pathlib.Path, sys.argv[1:])
(temporary / 'overlay.json').write_text(json.dumps({'Replace': {
    str(upstream / 'internal/orgpolicy/aep_contract_test.go'):
    str(repo / 'tests/contracts/upstream_orgpolicy_test.go.txt')
}}))
PY
go -C "$cozyai_dir" test -overlay="$test_dir/overlay.json" ./internal/orgpolicy -run '^TestAEPOrganizationPolicyContract$' -count=1
go -C "$cozyai_dir" test ./internal/organizationapi -count=1
