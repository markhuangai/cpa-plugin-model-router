//go:build !router_reader

package main

// Plain go test and source-only builds have no packaged executable.
var readerBinary []byte
