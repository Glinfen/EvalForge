package service

import (
	"reflect"
	"strings"
	"testing"
)

func TestExperimentNormalization(t *testing.T) {
	_, preflight, _ := catalogFixture(t)
	a := ExperimentInput{PreflightInput: preflight}
	a.ProfileIDs = append(a.ProfileIDs, "00000000-0000-4000-8000-000000000001")
	a.CaseIDs = []string{"z", "a"}
	b, err := normalizeExperiment(a)
	if err != nil {
		t.Fatal(err)
	}
	if a.CaseIDs[0] != "z" || b.CaseIDs[0] != "a" || b.RepeatCount != 1 || b.Purpose != "normal" {
		t.Fatal(a, b)
	}
	c := b
	c.CaseIDs = []string{"z", "a"}
	c.ProfileIDs = []string{b.ProfileIDs[1], b.ProfileIDs[0]}
	c, err = normalizeExperiment(c)
	if err != nil || !reflect.DeepEqual(b, c) {
		t.Fatal("set normalization unstable")
	}
	for _, tt := range []struct {
		name   string
		change func(*ExperimentInput)
	}{
		{"repeat", func(in *ExperimentInput) { in.RepeatCount = 2 }},
		{"duplicate profile", func(in *ExperimentInput) { in.ProfileIDs = []string{b.ProfileIDs[0], b.ProfileIDs[0]} }},
		{"duplicate case", func(in *ExperimentInput) { in.CaseIDs = []string{"a", "a"} }},
		{"oversized cases", func(in *ExperimentInput) { in.CaseIDs = make([]string, 51) }},
		{"oversized profiles", func(in *ExperimentInput) { in.ProfileIDs = make([]string, 3) }},
		{"name", func(in *ExperimentInput) { in.Name = strings.Repeat("题", 121) }},
		{"empty cases", func(in *ExperimentInput) { in.CaseIDs = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := b
			tt.change(&in)
			if _, err := normalizeExperiment(in); err == nil {
				t.Fatal("invalid selection accepted")
			}
		})
	}
}
