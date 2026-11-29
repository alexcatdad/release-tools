#!/bin/sh
# Build a pinned reltool from a local release-tools checkout.
#
#   install-reltool.sh SRC TAG COMMIT
#
# Fails unless TAG resolves to COMMIT in SRC, builds from that commit's
# tracked content only (never the working tree), and installs to
#   ${XDG_CACHE_HOME:-$HOME/.cache}/release-tools/COMMIT/reltool
# Consumers run this script from the pinned commit itself:
#   git -C SRC show COMMIT:scripts/install-reltool.sh | sh -s -- SRC TAG COMMIT
set -eu

[ $# -eq 3 ] || { echo "usage: install-reltool.sh SRC TAG COMMIT" >&2; exit 2; }
src=$1 tag=$2 commit=$3

case $commit in
*[!0-9a-f]* | "") echo "install-reltool: COMMIT must be a full commit hash" >&2; exit 2 ;;
esac
[ ${#commit} -eq 40 ] || { echo "install-reltool: COMMIT must be 40 hex characters" >&2; exit 2; }

resolved=$(git -C "$src" rev-parse --verify --quiet "refs/tags/$tag^{commit}") || {
	echo "install-reltool: tag $tag not found in $src (fetch tags first)" >&2
	exit 1
}
[ "$resolved" = "$commit" ] || {
	echo "install-reltool: tag $tag is $resolved, pinned commit is $commit" >&2
	exit 1
}

dest="${XDG_CACHE_HOME:-$HOME/.cache}/release-tools/$commit"
[ -x "$dest/reltool" ] && { echo "$dest/reltool"; exit 0; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM
git -C "$src" archive --format=tar "$commit" | tar -x -C "$work"
mkdir -p "$dest"
(cd "$work" && CGO_ENABLED=0 go build -trimpath \
	-ldflags "-X main.version=$tag -X main.commit=$commit" \
	-o "$dest/reltool.tmp" ./cmd/reltool)
mv "$dest/reltool.tmp" "$dest/reltool"
echo "$dest/reltool"
