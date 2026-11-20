package domain

import (
	"encoding/json"
	"testing"
)

func TestNativeOptionsPreserveMeteringOwnership(t *testing.T) {
	cases := []struct {
		raw     string
		allowed bool
	}{
		{`{}`, true}, {`{"max_iterations":8,"config":{"temperature":0.2}}`, true},
		{`{"config":{"model_api_key":"fixture"}}`, false},
		{`{"tools":[{"base_url":"http://example.invalid"}]}`, false},
		{`{"version":"latest"}`, false}, {`null`, false},
	}
	for _, c := range cases {
		if nativeOptionsValid(json.RawMessage(c.raw)) != c.allowed {
			t.Error(c.raw)
		}
	}
}
