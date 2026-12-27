#!/usr/bin/env bash
# Run from any directory with the same Go, Python and Node dependencies as CI.
set -euo pipefail
cd "$(dirname "$0")/.."
files=$(git ls-files -z -- '*.go' | xargs -0 gofmt -l)
if [[ -n "$files" ]]; then printf '%s\n' "$files"; exit 1; fi
go test -count=1 ./internal/architecture
go test ./internal/protocol ./internal/config
route_test=TestDocumentedRoutesRequireAuth
go test ./internal/transport/httpapi -list "^$route_test$" | grep -Fx "$route_test"
go test ./internal/transport/httpapi -run "^$route_test$"
python3 -B -m unittest discover -s scripts
for doc in README.md AGENTS.md docs/*.md; do
  python3 -B scripts/verify-refs.py "$doc"
done
ruff check sdk/python
ruff format --check sdk/python
python3 -m mypy --python-version 3.11 sdk/python/mote_sdk
(cd sdk/typescript && npm run typecheck && npm run lint && npm run format:check)
if [[ -n "${1:-}" ]]; then
  golangci-lint run -c .golangci-changes.yml --new-from-rev="$1" ./...
fi
