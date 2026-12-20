//go:build router_legacy_fixture

package main

// Only a candidate built for the source-checkout compatibility test accepts its fixture's digest.
var legacyFixtureDigest string

func acceptLegacyDigest(digest string) bool {
	return digest == legacyFixtureDigest && len(digest) == 64
}
