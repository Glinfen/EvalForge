package domain

import (
	"strings"
	"testing"
)

func TestBadCaseNotesRedactSecretsAndHostPaths(t *testing.T) {
	cases := []struct{ Input, Hidden string }{
		{"Authorization: Bearer PRIVATE_BEARER", "PRIVATE_BEARER"},
		{`{"token":"PRIVATE_TOKEN","x":1}`, "PRIVATE_TOKEN"},
		{"api_key=PRIVATE_KEY", "PRIVATE_KEY"},
		{"credential_ref=PRIVATE_REFERENCE", "PRIVATE_REFERENCE"},
		{"postgres://user:PRIVATE_PASSWORD@host/db", "PRIVATE_PASSWORD"},
		{`file D:\codes\private\runner.log`, `D:\codes\private`},
		{`file \\private-host\share\key`, "private-host"},
		{"see /data/private/run/output.log", "/data/private"},
		{"日志：/data/private/run/output.log", "/data/private"},
		{"日志/data/private/run/output.log", "/data/private"},
		{"path=[/home/private/output]", "/home/private"},
		{"file=/home/private/key", "/home/private"},
		{"sk-private_key_123456789", "private_key_123456789"},
	}
	for _, tc := range cases {
		got := RedactBadCaseText(tc.Input)
		if strings.Contains(got, tc.Hidden) {
			t.Fatalf("unredacted fixture %q", tc.Input)
		}
		if again := RedactBadCaseText(got); again != got {
			t.Fatalf("redaction not idempotent: %q -> %q", got, again)
		}
	}
	if got := RedactBadCaseText("normal src/main.go:12，工具执行失败\n保留中文备注", ""); got != "normal src/main.go:12，工具执行失败\n保留中文备注" {
		t.Fatal(got)
	}
	if got := RedactBadCaseText("bare PRIVATE_REFERENCE and PRIVATE_AUTH", "PRIVATE_REFERENCE", "PRIVATE_AUTH"); strings.Contains(got, "PRIVATE_") {
		t.Fatal(got)
	}
}
