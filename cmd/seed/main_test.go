package main

import (
	"io"
	"testing"
)

func TestSeedOptions(t *testing.T) {
	for _, tc := range []struct {
		args           []string
		revision, path string
		invalid        bool
	}{
		{nil, "1", "", false},
		{[]string{"--revision", "runner-v2"}, "runner-v2", "", false},
		{[]string{"--profiles", "reviewed.json"}, "1", "reviewed.json", false},
		{[]string{"--profiles", "reviewed.json", "--revision", "2"}, "", "", true},
		{[]string{"unexpected"}, "", "", true},
	} {
		opts, err := parseArgs(tc.args, io.Discard)
		if tc.invalid {
			if err == nil {
				t.Fatalf("accepted invalid options %v", tc.args)
			}
			continue
		}
		if err != nil || opts.Revision != tc.revision || opts.ProfilesPath != tc.path {
			t.Fatalf("%v: %+v %v", tc.args, opts, err)
		}
	}
}
