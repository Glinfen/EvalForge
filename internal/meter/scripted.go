package meter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"agentcontrolplane/internal/store"
)

// The authenticated attempt purpose selects this responder. It has no
// upstream transport and produces a distinct zero-charge physical receipt.
func (p *Proxy) serveScripted(w http.ResponseWriter, s store.UsageSession, id, wire string, stream bool) {
	rid := "acp-fixture-" + id
	now := time.Now().UTC()
	ctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	if err := p.Record(ctx, id, store.UsageEvidence{Source: "scripted_endpoint", Transport: "completed", Response: rid, ReportedModel: s.Model, HTTP: 200, Finished: &now, Outcome: "success"}); err != nil {
		http.Error(w, "meter_receipt_pending", 503)
		return
	}
	w.Header().Set("X-ACP-Request-Id", id)
	type obj = map[string]any
	content := "Scripted verification completed."
	msg := obj{"role": "assistant", "content": content}
	body := obj{"id": rid, "model": s.Model, "object": "chat.completion", "created": now.Unix(), "choices": []any{obj{"index": 0, "message": msg, "finish_reason": "stop"}}}
	if wire == "responses" {
		body = obj{"id": rid, "object": "response", "status": "completed", "model": s.Model, "output": []any{obj{"id": "msg_" + id, "type": "message", "role": "assistant", "status": "completed", "content": []any{obj{"type": "output_text", "text": content, "annotations": []any{}}}}}}
	}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(v any) { raw, _ := json.Marshal(v); fmt.Fprintf(w, "data: %s\n\n", raw) }
	if wire == "chat" {
		body["object"] = "chat.completion.chunk"
		body["choices"] = []any{obj{"index": 0, "delta": msg, "finish_reason": nil}}
		event(body)
		body["choices"] = []any{obj{"index": 0, "delta": obj{}, "finish_reason": "stop"}}
		event(body)
		fmt.Fprint(w, "data: [DONE]\n\n")
	} else {
		event(obj{"type": "response.created", "response": obj{"id": rid, "model": s.Model, "status": "in_progress", "output": []any{}}})
		event(obj{"type": "response.output_text.delta", "item_id": "msg_" + id, "output_index": 0, "content_index": 0, "delta": content})
		event(obj{"type": "response.output_item.done", "output_index": 0, "item": body["output"].([]any)[0]})
		event(obj{"type": "response.completed", "response": body})
	}
}
