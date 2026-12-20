#!/usr/bin/env bash
set -euo pipefail

# xgo calls this once per target with that target's compiler and cgo flags.
[[ "$1" == build ]]
shift
unset GOBIN
mkdir -p dist
mkdir dist/embedded-reader
cleanup() {
  rm -f dist/embedded-reader/reader
  rmdir dist/embedded-reader
}
trap cleanup EXIT
flags="-s -w"
if [[ "$(go env GOOS)" == linux ]]; then
  flags+=" -extldflags=-static"
fi
go build -tags=sqlite_omit_load_extension -trimpath -buildvcs=false -ldflags="$flags" -o dist/embedded-reader/reader ./cmd/legacy-reader
go build -tags=router_reader "$@"
