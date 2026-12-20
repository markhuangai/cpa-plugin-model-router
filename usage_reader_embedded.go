//go:build router_reader

package main

import _ "embed"

//go:embed dist/embedded-reader/reader
var readerBinary []byte
