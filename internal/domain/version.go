package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const ProtocolV2 = "2.0"
const MaxProtocolBytes = 1024 * 1024

var ErrProtocolVersion = errors.New("unsupported protocol version")
var SHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var ImagePattern = regexp.MustCompile(`^(sha256:[0-9a-f]{64}|[^[:space:]]+@sha256:[0-9a-f]{64})$`)
var utcTimestampPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)

// Version is explicit dispatch, not a best-effort fallback after v2 validation fails.
// Missing versions belong exclusively to historical v1 documents.
func Version(raw []byte, field string) (int, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return 0, errors.New("expected JSON object")
	}
	v, ok := obj[field]
	if !ok {
		return 1, nil
	}
	var name string
	if err := json.Unmarshal(v, &name); err != nil {
		return 0, ErrProtocolVersion
	}
	switch name {
	case "1.0":
		return 1, nil
	case ProtocolV2:
		return 2, nil
	default:
		return 0, ErrProtocolVersion
	}
}

// DecodeStrict rejects ambiguous JSON before hashing: duplicate keys, invalid
// UTF-8, unknown/case-aliased fields, trailing documents and oversized envelopes.
func DecodeStrict(raw []byte, dst any) error {
	if len(raw) > MaxProtocolBytes || !utf8.Valid(raw) {
		return errors.New("invalid JSON size or UTF-8")
	}
	if err := validEscapes(raw); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := checkValue(d); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		return err
	}
	return requiredFields(raw, reflect.TypeOf(dst).Elem())
}

func validEscapes(raw []byte) error {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) {
			break
		}
		if raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return fmt.Errorf("invalid Unicode escape")
		}
		n, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil {
			return err
		}
		i += 4
		if n >= 0xdc00 && n <= 0xdfff {
			return fmt.Errorf("unpaired Unicode surrogate")
		}
		if n >= 0xd800 && n <= 0xdbff {
			if i+6 >= len(raw) || string(raw[i+1:i+3]) != "\\u" {
				return fmt.Errorf("unpaired Unicode surrogate")
			}
			m, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || m < 0xdc00 || m > 0xdfff {
				return fmt.Errorf("unpaired Unicode surrogate")
			}
			i += 6
		}
	}
	return nil
}
func requiredFields(raw []byte, t reflect.Type) error {
	if t == reflect.TypeFor[json.RawMessage]() || t.Kind() == reflect.Interface {
		return nil
	}
	if t.Kind() == reflect.Pointer {
		if string(raw) == "null" {
			return nil
		}
		return requiredFields(raw, t.Elem())
	}
	if string(raw) == "null" {
		return fmt.Errorf("non-null field required")
	}
	if t.PkgPath() == "time" && t.Name() == "Time" {
		var s string
		if json.Unmarshal(raw, &s) != nil || !utcTimestampPattern.MatchString(s) || strings.HasPrefix(s, "0000-") {
			return fmt.Errorf("UTC timestamp required")
		}
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return err
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			value, ok := obj[name]
			if !ok {
				// Explicit additive extensions may be absent in older v2 files.
				// omitempty alone never weakens the existing wire contract.
				if f.Tag.Get("contract") == "optional" {
					continue
				}
				return fmt.Errorf("missing required field %s", name)
			}
			if err := requiredFields(value, f.Type); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			delete(obj, name)
		}
		// encoding/json accepts case-insensitive aliases even with
		// DisallowUnknownFields. Only exact JSON tags belong to this contract.
		for name := range obj {
			return fmt.Errorf("unknown field %s", name)
		}
	case reflect.Slice:
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		for _, v := range list {
			if err := requiredFields(v, t.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}
func checkValue(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := k.(string)
			if !ok || seen[key] {
				return errors.New("duplicate JSON key")
			}
			seen[key] = true
			if err = checkValue(d); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := checkValue(d); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected delimiter %q", delim)
	}
	_, err = d.Token()
	return err
}
