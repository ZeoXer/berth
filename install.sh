#!/bin/sh
# Installs the latest berth release on macOS or Linux:
#   curl -fsSL https://raw.githubusercontent.com/ZeoXer/berth/main/install.sh | sh
# Puts berth, berth-mcp and zbpack-json in ~/.local/bin (or $BERTH_INSTALL_DIR).
# Later updates: berth update
set -eu
repo=ZeoXer/berth
dir=${BERTH_INSTALL_DIR:-$HOME/.local/bin}

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	arm64 | aarch64) arch=arm64 ;;
	*) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;;
esac

url=$(curl -fsSL "https://api.github.com/repos/$repo/releases/latest" |
	grep -o "\"browser_download_url\": *\"[^\"]*-$os-$arch\.tar\.gz\"" |
	sed 's/.*"\(https[^"]*\)"$/\1/' | head -n 1)
if [ -z "$url" ]; then
	echo "the latest release has no package for $os/$arch; build from source instead (see README)" >&2
	exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
echo "downloading $url"
curl -fsSL "$url" | tar -xz -C "$tmp"
mkdir -p "$dir"
for f in berth berth-mcp zbpack-json; do
	install -m 0755 "$tmp"/*/"$f" "$dir/$f"
done
echo "installed in $dir"
case ":$PATH:" in
	*":$dir:"*) ;;
	*) echo "add $dir to your PATH" ;;
esac
"$dir/berth-mcp" -check
