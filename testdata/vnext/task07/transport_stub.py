"""Loopback-only deterministic transport. No upstream request or real model."""
import gzip
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import sys

mode, log = sys.argv[1], Path(sys.argv[2])
calls = 0


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        global calls
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        if self.headers.get("Content-Encoding") == "gzip":
            raw = gzip.decompress(raw)
        body = json.loads(raw)
        calls += 1
        with log.open("a") as output:
            output.write(json.dumps({"path": self.path, "model": body.get("model"),
                "reasoning": body.get("reasoning"), "reasoning_effort": body.get("reasoning_effort"),
                "selected_credential": self.headers.get("Authorization") == "Bearer synthetic-selected",
                "tool_count": len(body.get("tools") or []), "output_limit": next((body[k] for k in
                    ("max_tokens", "max_completion_tokens", "max_output_tokens") if k in body), None),
                "mode": mode, "real_model": False}) + "\n")
        if mode == "failure":
            self.send_json(400, {"error": {"message": "fixed provider failure", "type": "invalid_request_error"}})
            return
        if self.path.endswith("/chat/completions"):
            message = {"role": "assistant", "content": "fixture-ok: fixed transport response, no real model"}
            if mode == "approval":
                name, arguments = "create_file", {"path": "outside-policy.txt", "content": "must require approval"}
            elif mode == "matrix":
                names = {tool.get("function", {}).get("name") for tool in body.get("tools", [])}
                name = "finish" if "finish" in names else None
                arguments = {"message": "Scripted evaluation completed."}
            elif mode == "meter":
                name = None
            elif calls == 1:
                name, arguments = "replace_text", {"path": "calculator.py", "old_text": "return dividend // divisor", "new_text": "return dividend / divisor"}
            elif calls == 2:
                name, arguments = "run_tests", {}
            else:
                name = None
            if name:
                message["tool_calls"] = [{"id": f"call_{calls}", "type": "function", "function": {"name": name, "arguments": json.dumps(arguments)}}]
            self.send_json(200, {"id": f"chat_{calls}", "object": "chat.completion", "created": 1, "model": "fixture-model",
                "choices": [{"index": 0, "message": message, "finish_reason": "tool_calls" if name else "stop"}],
                "usage": {"prompt_tokens": 120, "completion_tokens": 7, "total_tokens": 127,
                          **({"prompt_cache_hit_tokens": 20, "prompt_cache_miss_tokens": 100} if mode in {"meter", "matrix"} else {})}})
            return
        message = {"id": "msg_fixture", "type": "message", "role": "assistant", "status": "completed",
            "content": [{"type": "output_text", "text": "fixture-ok", "annotations": []}]}
        response = {"id": "resp_fixture", "object": "response", "status": "completed", "model": "fixture-model",
            "output": [message], "usage": {"input_tokens": 120, "output_tokens": 7, "total_tokens": 127,
            "input_tokens_details": {"cached_tokens": 20}, "output_tokens_details": {"reasoning_tokens": 0}}}
        events = [{"type": "response.created", "response": {**response, "status": "in_progress", "output": []}},
            {"type": "response.output_item.added", "output_index": 0, "item": message},
            {"type": "response.output_text.delta", "item_id": "msg_fixture", "output_index": 0, "content_index": 0, "delta": "fixture-ok"},
            {"type": "response.output_item.done", "output_index": 0, "item": message},
            {"type": "response.completed", "response": response}]
        data = "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def send_json(self, status, value):
        data = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


server = ThreadingHTTPServer(("127.0.0.1", 0 if len(sys.argv) > 3 else 17891), Handler)
if len(sys.argv) > 3:
    Path(sys.argv[3]).write_text(str(server.server_port))
else:
    Path("/tmp/acp-stub-ready").write_text("ready")
server.serve_forever()
