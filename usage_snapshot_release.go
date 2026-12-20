//go:build !router_legacy_fixture

package main

func acceptLegacyDigest(digest string) bool { return digest == publishedLegacyDigest() }
