#!/bin/sh
# "package" never publishes. CI attests those archives before "publish".
set -eu
export LC_ALL=C
umask 022
mode=${1:-release}
case "$mode" in
    package|publish|release) ;;
    *) echo "usage: scripts/release.sh [package|publish|release]" >&2; exit 1 ;;
esac

tag=$(git describe --tags --exact-match 2>/dev/null || :)
commit=$(git rev-parse --short HEAD)
date=$(git log -1 --format=%cI)
epoch=$(git log -1 --format=%ct)
dirty=$(git status --porcelain)
if [ -n "$dirty" ]; then
    tag=""
    commit="$commit-dirty"
fi
if [ "$mode" != package ]; then
    [ -n "$tag" ] && [ "$tag" = "${GITHUB_REF_NAME:-$tag}" ] || {
        echo "Publication requires a clean checkout at the release tag." >&2
        exit 1
    }
fi

module=github.com/nogo/herald
flags="-s -w -X $module/cmd.commit=$commit -X $module/cmd.tag=$tag -X $module/cmd.date=$date"
amd=herald_linux_amd64.tar.gz
arm=herald_linux_arm64.tar.gz

if [ "$mode" != publish ]; then
    mkdir -p dist
    stage=$(mktemp -d dist/.package.XXXXXXXX)
    trap 'rm -rf "$stage"' EXIT
    for arch in amd64 arm64; do
        name=herald_linux_$arch
        dir=$stage/$name
        mkdir "$dir"
        echo "Building linux/$arch..."
        export CGO_ENABLED=0 GOOS=linux GOARCH=$arch
        go build -trimpath -ldflags "$flags" -o "$dir/herald" .
        cp LICENSE "$dir/"
        scripts/licenses.sh > "$dir/THIRD_PARTY_LICENSES"
        tar --sort=name --mtime="@$epoch" --owner=0 --group=0 --numeric-owner \
            -czf "$stage/$name.tar.gz" -C "$stage" "$name"
    done
    (cd "$stage" && sha256sum "$amd" "$arm" > checksums.txt)
    sync "$stage/$amd" "$stage/$arm" "$stage/checksums.txt"
    mv "$stage/$amd" "$stage/$arm" "$stage/checksums.txt" dist/
    sync dist .
fi

(cd dist && sha256sum "$amd" "$arm" | cmp - checksums.txt)
if [ "$mode" = package ]; then exit 0; fi

# Publish exactly the files checked above. Keep the migration warning from
# the annotated tag above GitHub's generated notes.
set -- "dist/$amd" "dist/$arm" dist/checksums.txt --generate-notes --verify-tag
if [ "$(git cat-file -t "$tag")" = tag ]; then
    set -- "$@" --notes "$(git tag -l --format='%(contents)' "$tag")"
fi
gh release create "$tag" "$@"
