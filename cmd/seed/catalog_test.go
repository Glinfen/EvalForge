package main

import (
	"io"
	"testing"
)

func TestCatalogSeedMode(t *testing.T) {
	for _, args := range [][]string{{"--catalog-v2", "catalog.json", "--profiles", "old.json"}, {"--catalog-v2", "catalog.json", "--revision", "1"}, {"--catalog-v2", ""}} {
		if _, err := parseArgs(args, io.Discard); err == nil {
			t.Fatalf("accepted ambiguous mode: %v", args)
		}
	}
	opts, err := parseArgs([]string{"--catalog-v2", "catalog.json"}, io.Discard)
	if err != nil || opts.CatalogPath != "catalog.json" {
		t.Fatal(opts, err)
	}
}
