#!/bin/sh
# Build and publish a Mote release to GitHub.
#
# Only these platforms are published:
#   macOS arm64, Linux amd64, Windows amd64
#
# Usage:
#   scripts/release.sh <version> [--notes-file FILE] [--skip-tests] [--dry-run]
#
# <version> may be "2.0.3" or "v2.0.3".
set -eu

usage() {
  cat <<'EOF'
Usage: scripts/release.sh <version> [options]

Options:
  --notes-file FILE  Use FILE as the GitHub release notes
  --skip-tests       Skip Go, Python, and TypeScript SDK tests before publishing
  --dry-run          Validate the release plan without changing or pushing anything
  -h, --help         Show this help

The script bumps the version, runs tests, builds macOS arm64, Linux amd64 and
Windows amd64 binaries, creates and pushes the release tag, and publishes the
GitHub release with SHA256SUMS.
EOF
}

die() {
  echo "release: $*" >&2
  exit 1
}

VERSION=""
NOTES_FILE=""
SKIP_TESTS=0
DRY_RUN=0
CALL_DIR=$(pwd)

while [ $# -gt 0 ]; do
  case "$1" in
    --notes-file)
      [ $# -ge 2 ] || { usage >&2; exit 2; }
      NOTES_FILE=$2
      shift 2
      ;;
    --skip-tests)
      SKIP_TESTS=1
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      echo "release: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
    *)
      [ -z "$VERSION" ] || { echo "release: unexpected argument: $1" >&2; usage >&2; exit 2; }
      VERSION=$1
      shift
      ;;
  esac
done

[ -n "$VERSION" ] || { usage >&2; exit 2; }
VERSION=${VERSION#v}
printf '%s\n' "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || die "invalid version '$VERSION'; expected X.Y.Z"
TAG="v$VERSION"

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"

TMP_DIR=""
APPLIED_BUMP=0
COMMITTED_BUMP=0
cleanup() {
  status=$?
  if [ "$status" -ne 0 ] && [ "$APPLIED_BUMP" -eq 1 ] && [ "$COMMITTED_BUMP" -eq 0 ]; then
    git reset -q -- internal/version/version.go README.md sdk/python/pyproject.toml sdk/python/mote_sdk/__init__.py sdk/typescript/src/index.ts sdk/typescript/package.json sdk/typescript/package-lock.json 2>/dev/null || true
    git checkout -- internal/version/version.go README.md sdk/python/pyproject.toml sdk/python/mote_sdk/__init__.py sdk/typescript/src/index.ts sdk/typescript/package.json sdk/typescript/package-lock.json 2>/dev/null || true
  fi
  if [ -n "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT HUP TERM

for cmd in go git gh perl node npm; do
  command -v "$cmd" >/dev/null 2>&1 || die "required command not found: $cmd"
done
if [ "$SKIP_TESTS" -eq 0 ]; then
  command -v python3 >/dev/null 2>&1 || die "required command not found: python3 (or use --skip-tests)"
fi

if [ -n "$NOTES_FILE" ]; then
  case "$NOTES_FILE" in
    /*) ;;
    *) NOTES_FILE="$CALL_DIR/$NOTES_FILE" ;;
  esac
  [ -f "$NOTES_FILE" ] || die "notes file not found: $NOTES_FILE"
fi

if [ -n "$(git status --porcelain)" ]; then
  die "working tree is not clean; commit or stash changes first"
fi

branch=$(git symbolic-ref --short HEAD 2>/dev/null || true)
[ "$branch" = "main" ] || die "releases must be cut from main (current: ${branch:-detached HEAD})"

gh auth status >/dev/null 2>&1 || die "gh is not authenticated; run 'gh auth login' first"

if gh release view "$TAG" >/dev/null 2>&1; then
  die "GitHub release $TAG already exists"
fi

if git rev-parse -q --verify "refs/tags/$TAG" >/dev/null 2>&1; then
  tag_commit=$(git rev-list -n1 "$TAG")
  head_commit=$(git rev-parse HEAD)
  [ "$tag_commit" = "$head_commit" ] || die "tag $TAG points to $tag_commit, not HEAD ($head_commit)"
fi

version_go=$(sed -n 's/^const Version = "\([^"]*\)"$/\1/p' internal/version/version.go)
version_readme=$(sed -n 's/^\[Mote \([0-9][0-9.]*\)\](https:\/\/github\.com\/zhimoe\/mote\/releases\/tag\/v\1).*$/\1/p' README.md | head -n 1)
version_pyproject=$(sed -n 's/^version = "\([^"]*\)"$/\1/p' sdk/python/pyproject.toml)
version_sdk=$(sed -n 's/^__version__ = "\([^"]*\)"$/\1/p' sdk/python/mote_sdk/__init__.py)
version_ts=$(node -e 'console.log(JSON.parse(require("fs").readFileSync("sdk/typescript/package.json","utf8")).version)')

version_ts_src=$(sed -n 's/^export const VERSION = "\([^"]*\)";$/\1/p' sdk/typescript/src/index.ts)
version_ts_lock=$(node -e 'const l=require("./sdk/typescript/package-lock.json"); if(l.version===l.packages[""].version) console.log(l.version)')

NEED_BUMP=0
if [ "$version_go" != "$VERSION" ] || [ "$version_readme" != "$VERSION" ] || [ "$version_pyproject" != "$VERSION" ] || [ "$version_sdk" != "$VERSION" ] || [ "$version_ts" != "$VERSION" ] || [ "$version_ts_src" != "$VERSION" ] || [ "$version_ts_lock" != "$VERSION" ]; then
  [ -z "${tag_commit:-}" ] || die "version files disagree with existing tag $TAG"
  NEED_BUMP=1
fi

if [ "$DRY_RUN" -eq 1 ]; then
  echo "Dry run for Mote $VERSION ($TAG)"
  if [ "$NEED_BUMP" -eq 1 ]; then
    echo "  would update version files:"
    echo "    internal/version/version.go ($version_go)"
    echo "    README.md ($version_readme)"
    echo "    sdk/python/pyproject.toml ($version_pyproject)"
    echo "    sdk/python/mote_sdk/__init__.py ($version_sdk)"
    echo "    sdk/typescript/src/index.ts ($version_ts_src)"
    echo "    sdk/typescript/package.json ($version_ts)"
    echo "    sdk/typescript/package-lock.json"
    echo "  would commit: chore(release): bump version to $VERSION"
  else
    echo "  version files already set to $VERSION"
  fi
  if [ "$SKIP_TESTS" -eq 0 ]; then
    echo "  would run Go tests and Python and TypeScript SDK tests"
  fi
  echo "  would build:"
  echo "    dist/mote-darwin-arm64"
  echo "    dist/mote-linux-amd64"
  echo "    dist/mote-windows-amd64.exe"
  echo "    dist/SHA256SUMS"
  echo "  would create/push tag $TAG"
  echo "  would publish GitHub release $TAG"
  exit 0
fi

if [ "$NEED_BUMP" -eq 1 ]; then
  APPLIED_BUMP=1
  echo "==> Updating version to $VERSION"
  VERSION="$VERSION" perl -pi -e 's/^const Version = "[^"]*"/const Version = "$ENV{VERSION}"/' internal/version/version.go
  VERSION="$VERSION" perl -pi -e 's|^\[Mote [0-9]+\.[0-9]+\.[0-9]+\]\(https://github\.com/zhimoe/mote/releases/tag/v[0-9]+\.[0-9]+\.[0-9]+\)|[Mote $ENV{VERSION}](https://github.com/zhimoe/mote/releases/tag/v$ENV{VERSION})|' README.md
  VERSION="$VERSION" perl -pi -e 's/^version = "[^"]*"/version = "$ENV{VERSION}"/' sdk/python/pyproject.toml
  VERSION="$VERSION" perl -pi -e 's/^__version__ = "[^"]*"/__version__ = "$ENV{VERSION}"/' sdk/python/mote_sdk/__init__.py
  VERSION="$VERSION" perl -pi -e 's/^export const VERSION = "[^"]*";/export const VERSION = "$ENV{VERSION}";/' sdk/typescript/src/index.ts
  VERSION="$VERSION" node -e '
    const fs = require("fs");
    const v = process.env.VERSION;
    const pkgPath = "sdk/typescript/package.json";
    const pkg = JSON.parse(fs.readFileSync(pkgPath, "utf8"));
    pkg.version = v;
    fs.writeFileSync(pkgPath, JSON.stringify(pkg, null, 2) + "\n");
    const lockPath = "sdk/typescript/package-lock.json";
    const lock = JSON.parse(fs.readFileSync(lockPath, "utf8"));
    lock.version = v;
    if (lock.packages && lock.packages[""]) lock.packages[""].version = v;
    fs.writeFileSync(lockPath, JSON.stringify(lock, null, 2) + "\n");
  '

  for pair in \
    "internal/version/version.go:$(sed -n 's/^const Version = "\([^"]*\)"$/\1/p' internal/version/version.go)" \
    "README.md:$(sed -n 's/^\[Mote \([0-9][0-9.]*\)\](https:\/\/github\.com\/zhimoe\/mote\/releases\/tag\/v\1).*$/\1/p' README.md | head -n 1)" \
    "sdk/python/pyproject.toml:$(sed -n 's/^version = "\([^"]*\)"$/\1/p' sdk/python/pyproject.toml)" \
    "sdk/python/mote_sdk/__init__.py:$(sed -n 's/^__version__ = "\([^"]*\)"$/\1/p' sdk/python/mote_sdk/__init__.py)" \
    "sdk/typescript/src/index.ts:$(sed -n 's/^export const VERSION = "\([^"]*\)";$/\1/p' sdk/typescript/src/index.ts)" \
    "sdk/typescript/package.json:$(node -e 'console.log(JSON.parse(require("fs").readFileSync("sdk/typescript/package.json","utf8")).version)')" \
    "sdk/typescript/package-lock.json:$(node -e 'const l=JSON.parse(require("fs").readFileSync("sdk/typescript/package-lock.json","utf8")); console.log(l.packages && l.packages[""] ? l.packages[""].version : "")')"; do
    [ "${pair#*:}" = "$VERSION" ] || die "failed to update version in ${pair%%:*}"
  done
fi

if [ "$SKIP_TESTS" -eq 0 ]; then
  echo "==> Running Go tests"
  go test ./...

  echo "==> Running Python SDK tests"
  TMP_DIR=$(mktemp -d)
  go build -o "$TMP_DIR/mote" ./cmd/mote
  MOTE_TEST_BIN="$TMP_DIR/mote" PYTHONPATH="$ROOT/sdk/python" \
    python3 -m unittest discover -s "$ROOT/sdk/python/tests" -q

  echo "==> Running TypeScript SDK tests"
  (cd "$ROOT/sdk/typescript" && npm ci --no-audit --no-fund >/dev/null && MOTE_TEST_BIN="$TMP_DIR/mote" npm test)
fi

echo "==> Building release binaries"
DIST="$ROOT/dist"
mkdir -p "$DIST"
rm -f "$DIST"/mote-* "$DIST"/SHA256SUMS

build() {
  os=$1
  arch=$2
  name=$3
  echo "    $name"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w" -o "$DIST/$name" ./cmd/mote
}

build darwin arm64 mote-darwin-arm64
build linux amd64 mote-linux-amd64
build windows amd64 mote-windows-amd64.exe

(
  cd "$DIST"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum mote-darwin-arm64 mote-linux-amd64 mote-windows-amd64.exe > SHA256SUMS
  else
    shasum -a 256 mote-darwin-arm64 mote-linux-amd64 mote-windows-amd64.exe > SHA256SUMS
  fi
)

if [ "$NEED_BUMP" -eq 1 ]; then
  echo "==> Committing version bump"
  git add internal/version/version.go README.md sdk/python/pyproject.toml sdk/python/mote_sdk/__init__.py sdk/typescript/src/index.ts sdk/typescript/package.json sdk/typescript/package-lock.json
  git commit -m "chore(release): bump version to $VERSION"
  COMMITTED_BUMP=1
fi

if ! git rev-parse -q --verify "refs/tags/$TAG" >/dev/null 2>&1; then
  echo "==> Creating tag $TAG"
  git tag -a "$TAG" -m "Mote $VERSION"
fi

echo "==> Pushing main and $TAG"
git push origin main
git push origin "refs/tags/$TAG"

if [ -z "$NOTES_FILE" ]; then
  TMP_DIR=${TMP_DIR:-$(mktemp -d)}
  NOTES_FILE="$TMP_DIR/notes.md"
  prev_tag=$(git describe --tags --abbrev=0 --exclude="$TAG" HEAD 2>/dev/null || true)
  {
    echo "Mote $VERSION"
    echo
    if [ -n "$prev_tag" ]; then
      changes=$(git log --pretty=format:'- %s' "$prev_tag..HEAD" | grep -v '^- chore(release): bump version to ' || true)
      if [ -n "$changes" ]; then
        printf '%s\n' "$changes"
      else
        echo "Version bump release."
      fi
    else
      echo "Initial release."
    fi
    echo
    echo "Platforms: macOS arm64, Linux amd64, Windows amd64."
  } > "$NOTES_FILE"
fi

echo "==> Publishing GitHub release $TAG"
gh release create "$TAG" \
  --verify-tag \
  --title "Mote $VERSION" \
  --notes-file "$NOTES_FILE" \
  "$DIST/mote-darwin-arm64" \
  "$DIST/mote-linux-amd64" \
  "$DIST/mote-windows-amd64.exe" \
  "$DIST/SHA256SUMS"

echo "==> Released Mote $VERSION"
gh release view "$TAG" --json url --jq '.url'
