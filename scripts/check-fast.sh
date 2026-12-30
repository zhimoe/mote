#!/usr/bin/env bash
# Run from any directory with the same Go, Python and Node dependencies as CI.
set -euo pipefail
cd "$(dirname "$0")/.."
files=$(git ls-files -z -- '*.go' | xargs -0 gofmt -l)
if [[ -n "$files" ]]; then printf '%s\n' "$files"; exit 1; fi
go mod tidy -diff
go vet ./...
go test -count=1 ./internal/architecture ./internal/version
go test ./internal/protocol ./internal/config
route_test=TestDocumentedRoutesRequireAuth
go test ./internal/transport/httpapi -list "^$route_test$" | grep -Fx "$route_test"
go test ./internal/transport/httpapi -run "^$route_test$"
python3 -B -m unittest discover -s scripts
while IFS= read -r -d '' doc; do
  python3 -B scripts/verify-refs.py "$doc"
done < <(git ls-files -z -- README.md AGENTS.md 'docs/*.md' 'sdk/*/README.md')
ruff check sdk/python
ruff format --check sdk/python
if python3 -c "import mypy" >/dev/null 2>&1; then
  python3 -m mypy --config-file sdk/python/pyproject.toml sdk/python/mote_sdk
elif command -v mypy >/dev/null 2>&1; then
  mypy --config-file sdk/python/pyproject.toml sdk/python/mote_sdk
elif command -v uvx >/dev/null 2>&1; then
  uvx --with 'httpx>=0.27,<1' mypy --config-file sdk/python/pyproject.toml sdk/python/mote_sdk
else
  echo "error: mypy not found (install mypy or uv)" >&2
  exit 1
fi
(cd sdk/typescript && npm run typecheck && npm run lint && npm run format:check)
GOLANGCI_BIN=""
if command -v golangci-lint >/dev/null 2>&1; then
  GOLANGCI_BIN="$(command -v golangci-lint)"
elif [[ -x "$(go env GOPATH)/bin/golangci-lint" ]]; then
  GOLANGCI_BIN="$(go env GOPATH)/bin/golangci-lint"
fi
if [[ -n "$GOLANGCI_BIN" ]]; then
  "$GOLANGCI_BIN" run ./...
  if [[ -n "${1:-}" ]]; then
    "$GOLANGCI_BIN" run -c .golangci-changes.yml --new-from-rev="$1" ./...
  fi
elif [[ -n "${CI:-}" || -n "${1:-}" ]]; then
  echo "error: golangci-lint not found" >&2
  exit 1
fi
