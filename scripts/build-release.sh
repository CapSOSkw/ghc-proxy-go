#!/usr/bin/env bash
# macOS/Linux: ./scripts/build-release.sh [--allow-dirty] vX.Y.Z [output-directory]
# Requires Git, Go, tar (BSD or GNU), gzip, zip, and sha256sum or shasum.
# Verify before publishing: go run ./tools/verifybin -version vX.Y.Z dist
set -euo pipefail

fail() { printf '%s\n' "$*" >&2; exit 1; }
allow_dirty=false
if [[ ${1:-} == --allow-dirty ]]; then
    allow_dirty=true
    shift
fi
[[ $# -le 2 && ${1:-} =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "Expected vX.Y.Z [output-directory]"
version=$1
out=${2:-dist}
if [[ $# == 2 && $out != /* ]]; then out="$PWD/$out"; fi
cd "$(dirname "$0")/.."

if $allow_dirty; then
    echo 'Test build only (--allow-dirty). Do not publish.' >&2
    commit=$(git rev-parse --verify HEAD 2>/dev/null || echo unknown)
else
    commit=$(git rev-parse --verify HEAD)
    status=$(git status --porcelain --untracked-files=all)
    [[ -z $status ]] || fail "Dirty working tree"
    tag=$(git rev-parse --verify --quiet "refs/tags/$version^{commit}" || true)
    [[ $tag == "$commit" ]] || fail "Missing tag $version at HEAD"
fi
mkdir -p "$out"
out=$(cd "$out" && pwd)
entries=$(ls -A "$out")
[[ -z $entries ]] || fail "Output directory must be empty: $out"

tmp=$(mktemp -d)
trap 'rm -r "$tmp"' EXIT
mkdir "$tmp/assets"
pkg=$(go list -f '{{.ImportPath}}' ./internal/buildinfo)
flags="-s -w -X $pkg.Version=$version -X $pkg.Commit=$commit"
if command -v sha256sum >/dev/null; then hash=(sha256sum); else hash=(shasum -a 256); fi
if [[ $(tar --version) == *bsdtar* ]]; then
    owner=(--uid 0 --gid 0 --uname root --gname root)
else
    owner=(--owner=0 --group=0 --numeric-owner)
fi

for target in darwin_arm64 windows_amd64 linux_amd64 linux_arm64; do
    echo "==> $target $version ($commit)"
    name=ghc-proxy-go
    asset="ghc-proxy-go_${version}_$target"
    if [[ $target == windows_* ]]; then
        name+=.exe
        asset+=.zip
    else
        asset+=.tar.gz
    fi
    GOOS=${target%_*} GOARCH=${target#*_} CGO_ENABLED=0 \
        go build -trimpath -ldflags "$flags" -o "$tmp/$name" ./cmd/ghc-proxy-go
    if [[ $target == windows_* ]]; then
        zip -q -X -j "$tmp/assets/$asset" "$tmp/$name"
    else
        chmod 0755 "$tmp/$name"
        # Block size 1 avoids padding after the end of the archive (verifybin).
        COPYFILE_DISABLE=1 tar --format=ustar "${owner[@]}" -b 1 -cf - -C "$tmp" "$name" | gzip -n > "$tmp/assets/$asset"
    fi
    (cd "$tmp/assets" && "${hash[@]}" "$asset") >> "$tmp/assets/SHA256SUMS.txt"
done
mv "$tmp/assets/"* "$out/"
echo "Built $out"
