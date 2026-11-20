package main

import (
	"agentcontrolplane/internal/store"
	"bufio"
	"encoding/json"
	"io"
	"math"
	"reflect"
	"sort"
)

func complete(c store.Counters) bool {
	return c.Input != nil && c.Cached != nil && c.Output != nil && *c.Cached >= 0 && *c.Cached <= *c.Input && *c.Output >= 0
}
func observedTokens(rows []store.HistoricalLine) store.Counters {
	var input, cached, output int64
	seen := false
	for _, r := range rows {
		c := r.Tokens
		if !complete(c) {
			continue
		}
		if *c.Input > math.MaxInt64-input || *c.Output > math.MaxInt64-output {
			return store.Counters{}
		}
		seen = true
		input += *c.Input
		cached += *c.Cached
		output += *c.Output
	}
	if !seen {
		return store.Counters{}
	}
	return store.Counters{Input: &input, Cached: &cached, Output: &output}
}
func uniqueLines(rows []store.HistoricalLine) []store.HistoricalLine {
	seen := map[string]store.HistoricalLine{}
	conflict := map[string]bool{}
	for _, r := range rows {
		if other, ok := seen[r.ID]; ok && (other.Logical != r.Logical || !reflect.DeepEqual(r.Tokens, other.Tokens)) {
			conflict[r.ID] = true
		}
		seen[r.ID] = r
	}
	out := make([]store.HistoricalLine, 0, len(seen))
	for k, r := range seen {
		if conflict[k] {
			r.Tokens = store.Counters{}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// The physical PatchLoop attempt must appear in the start journal with the same
// logical request. Codex usage is a delta only on token_usage_record with a response ID.
func nativeRequests(r io.Reader, agent, sha string) ([]store.HistoricalLine, error) {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 64<<20)
	var out []store.HistoricalLine
	starts := map[string]string{}
	matched := map[string]bool{}
	first := true
	for scan.Scan() {
		var e struct {
			Type    string
			Attempt string `json:"attempt_id"`
			Logical string `json:"request_id"`
			Usage   struct {
				Input          *int64 `json:"input_tokens"`
				Output         *int64 `json:"output_tokens"`
				Cached         *int64 `json:"cache_hit_tokens"`
				InputReported  bool   `json:"input_tokens_reported"`
				OutputReported bool   `json:"output_tokens_reported"`
			}
			Payload struct {
				ID     string `json:"response_id"`
				Forked string `json:"forked_from_id"`
				Usage  struct {
					Input  *int64 `json:"input_tokens"`
					Output *int64 `json:"output_tokens"`
					Cached *int64 `json:"cached_input_tokens"`
				}
			}
		}
		if json.Unmarshal(scan.Bytes(), &e) != nil {
			return out, nil
		}
		if first && ((agent == "codex" && (e.Type != "session_meta" || e.Payload.Forked != "")) || agent == "patchloop" && e.Type != "request_started") {
			return nil, nil
		}
		first = false
		if agent == "codex" && e.Type == "token_usage_record" && e.Payload.ID != "" {
			u := e.Payload.Usage
			out = append(out, store.HistoricalLine{ID: e.Payload.ID, SHA: sha, Tokens: store.Counters{Input: u.Input, Cached: u.Cached, Output: u.Output}})
		}
		if agent != "patchloop" || e.Attempt == "" || e.Logical == "" {
			continue
		}
		switch e.Type {
		case "attempt_started":
			if old, ok := starts[e.Attempt]; ok && old != e.Logical {
				return nil, nil
			}
			starts[e.Attempt] = e.Logical
		case "usage":
			if starts[e.Attempt] != e.Logical {
				continue
			}
			c := store.Counters{}
			if e.Usage.InputReported && e.Usage.OutputReported {
				c = store.Counters{Input: e.Usage.Input, Cached: e.Usage.Cached, Output: e.Usage.Output}
			}
			out = append(out, store.HistoricalLine{ID: e.Attempt, Logical: e.Logical, SHA: sha, Tokens: c})
			matched[e.Attempt] = true
		}
	}
	for id, logical := range starts {
		if !matched[id] {
			out = append(out, store.HistoricalLine{ID: id, Logical: logical, SHA: sha})
		}
	}
	return out, scan.Err()
}
