package service

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCursorValidation(t *testing.T) {
	c := cursor{Time: time.Now().UTC(), ID: uuid.NewString(), State: "running"}
	raw, _ := json.Marshal(c)
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	got, err := decodeCursor(encoded, "running")
	if err != nil || got.ID != c.ID {
		t.Fatal(err)
	}
	for _, value := range []string{"!", strings.Repeat("x", 1025), base64.RawURLEncoding.EncodeToString([]byte(`{"id":"bad"}`)), base64.RawURLEncoding.EncodeToString(append(raw, []byte(` {}`)...))} {
		if _, err = decodeCursor(value, "running"); err == nil {
			t.Fatal("invalid cursor accepted")
		}
	}
	if _, err = decodeCursor(encoded, "succeeded"); err == nil {
		t.Fatal("cursor reused across filters")
	}
}
