package meter

import (
	"encoding/json"
	"maps"
	"strings"
	"time"

	"agentcontrolplane/internal/store"
)

type observer struct {
	e                         store.UsageEvidence
	terminal, usage, conflict bool
	sent                      time.Time
}

func opaque(s string) string {
	if len(s) > 160 {
		return ""
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:/", r)) {
			return ""
		}
	}
	return s
}
func object(b json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	return m
}
func value(b json.RawMessage) string { var s string; _ = json.Unmarshal(b, &s); return s }
func (o *observer) output() {
	if o.e.FirstOutput == nil {
		now := time.Now()
		t := now.UTC()
		o.e.FirstOutput = &t
		if !o.sent.IsZero() {
			ms := now.Sub(o.sent).Milliseconds()
			o.e.FirstDeltaMS = &ms
		}
	}
}
func (o *observer) consume(data []byte, wire string, stream bool) {
	if wire == "chat" && stream && string(data) == "[DONE]" {
		o.terminal = true
		return
	}
	m := object(data)
	if m == nil {
		return
	}
	typ := value(m["type"])
	if typ == "error" || typ == "response.failed" || typ == "response.incomplete" || m["error"] != nil && string(m["error"]) != "null" {
		o.e.Outcome = "error"
	}
	if wire == "responses" && stream {
		if strings.HasSuffix(typ, ".delta") && value(m["delta"]) != "" {
			o.output()
		}
		if typ != "response.completed" && typ != "response.incomplete" && typ != "response.failed" {
			return
		}
		o.terminal = true
		m = object(m["response"])
	} else if wire == "chat" {
		var choices []struct {
			Delta, Message struct {
				Content, Reasoning_Content string
				Tool_Calls                 []json.RawMessage
			}
		}
		_ = json.Unmarshal(m["choices"], &choices)
		for _, v := range choices {
			if stream && (v.Delta.Content != "" || v.Delta.Reasoning_Content != "" || toolOutput(v.Delta.Tool_Calls)) {
				o.output()
			}
		}
	}
	u := object(m["usage"])
	if !stream && wire == "responses" {
		switch value(m["status"]) {
		case "failed", "incomplete", "cancelled":
			o.e.Outcome = "error"
			o.terminal = true
		case "completed":
			o.terminal = true
		}
	}
	if !o.terminal && u == nil {
		return
	}
	if response := opaque(value(m["id"])); response != "" {
		o.conflict = o.conflict || o.e.Response != "" && o.e.Response != response
		if o.e.Response == "" {
			o.e.Response = response
		}
	}
	if model := opaque(value(m["model"])); model != "" {
		o.conflict = o.conflict || o.e.ReportedModel != "" && o.e.ReportedModel != model
		if o.e.ReportedModel == "" {
			o.e.ReportedModel = model
		}
	}
	if u == nil {
		return
	}
	counters := map[string]int64{}
	get := func(src map[string]json.RawMessage, key, path string) *int64 {
		var n int64
		if len(src[key]) == 0 || string(src[key]) == "null" || json.Unmarshal(src[key], &n) != nil || n < 0 {
			return nil
		}
		counters[path+key] = n
		return &n
	}
	var c store.Counters
	if wire == "chat" {
		c.Input = get(u, "prompt_tokens", "")
		c.Output = get(u, "completion_tokens", "")
		c.Reasoning = get(object(u["completion_tokens_details"]), "reasoning_tokens", "completion_tokens_details.")
		c.Cached = get(u, "prompt_cache_hit_tokens", "")
		detail := get(object(u["prompt_tokens_details"]), "cached_tokens", "prompt_tokens_details.")
		if c.Cached == nil {
			c.Cached = detail
		} else if detail != nil && *detail != *c.Cached {
			o.conflict = true
		}
		miss := get(u, "prompt_cache_miss_tokens", "")
		if miss != nil && c.Input != nil && c.Cached != nil && *c.Input-*c.Cached != *miss {
			o.conflict = true
		}
	} else {
		c.Input = get(u, "input_tokens", "")
		c.Output = get(u, "output_tokens", "")
		c.Reasoning = get(object(u["output_tokens_details"]), "reasoning_tokens", "output_tokens_details.")
		c.Cached = get(object(u["input_tokens_details"]), "cached_tokens", "input_tokens_details.")
	}
	if o.usage {
		o.conflict = o.conflict || !maps.Equal(o.e.NativeCounters, counters)
		return
	}
	o.e.NativeCounters = counters
	o.e.Counters = c
	o.terminal, o.usage = true, true
}

func toolOutput(calls []json.RawMessage) bool {
	for _, call := range calls {
		f := object(object(call)["function"])
		if value(f["name"]) != "" || value(f["arguments"]) != "" {
			return true
		}
	}
	return false
}
