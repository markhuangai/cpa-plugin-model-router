#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

tag=$1
number='(0|[1-9][0-9]*)'
if [[ ! "$tag" =~ ^v${number}\.${number}\.${number}-rc\.[1-9][0-9]*$ ]]; then
  echo "Expected a release candidate such as v0.8.0-rc.1" >&2
  exit 2
fi
if [[ $# == 1 ]]; then
  exit 0
fi

cd "$2"
version=${tag#v}
archives=(model-router_"${version}"_{darwin,linux,windows}_{amd64,arm64}.zip)
files=(*.zip)
[[ ${#files[@]} == 6 ]]
for archive in "${archives[@]}"; do
  case "$archive" in
    *_windows_*) extension=dll ;;
    *_darwin_*) extension=dylib ;;
    *_linux_*) extension=so ;;
  esac
  entry=$(unzip -Z1 "$archive")
  [[ "$entry" == "model-router.$extension" ]]
  unzip -tq "$archive"
done
# Compare the entire manifest, including names, before renaming anything.
sha256sum "${archives[@]}" | diff -u checksums.txt -

if [[ ${3:-} == promote ]]; then
  stable=${version%-rc.*}
  for archive in "${archives[@]}"; do
    mv -- "$archive" "${archive/"$version"/"$stable"}"
  done
  sha256sum model-router_*.zip > checksums.txt
fi
