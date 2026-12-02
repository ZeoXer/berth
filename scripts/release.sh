#!/usr/bin/env bash
# Builds downloadable packages of berth into dist/: one archive per platform
# with berth, berth-mcp and zbpack-json side by side (berth-mcp finds
# zbpack-json next to itself). Windows gets a .zip, the others a .tar.gz.
#
#   scripts/release.sh                 # the default platforms
#   scripts/release.sh windows/amd64   # only these
set -euo pipefail
cd "$(dirname "$0")/.."

# VERSION is the release tag in CI; locally, git describe.
version=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
platforms=("$@")
if [ ${#platforms[@]} -eq 0 ]; then
	platforms=(windows/amd64 darwin/arm64 darwin/amd64 linux/amd64 linux/arm64)
fi

rm -rf dist && mkdir -p dist
for p in "${platforms[@]}"; do
	goos=${p%/*} goarch=${p#*/}
	ext=""; [ "$goos" = windows ] && ext=.exe
	name="berth-$version-$goos-$goarch"
	out="dist/$name"
	mkdir -p "$out"
	echo "== $p"
	export GOOS=$goos GOARCH=$goarch CGO_ENABLED=0
	go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$out/berth$ext" ./cmd/berth
	go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$out/berth-mcp$ext" ./cmd/berth-mcp
	(cd tools/zbpack-json && go build -trimpath -ldflags "-s -w" -o "../../$out/zbpack-json$ext" .)
	unset GOOS GOARCH CGO_ENABLED
	if [ "$goos" = windows ]; then
		(cd dist && zip -qr "$name.zip" "$name")
	else
		tar -C dist -czf "dist/$name.tar.gz" "$name"
	fi
	rm -rf "$out"
done
ls -lh dist
