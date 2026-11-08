"""Opt-in native CLI fixture capture with a loopback stub, never a model service.

Run with --codex /absolute/path/to/codex[.exe] --output build/.../fresh-directory.
No user auth/config is inherited; the stub returns fixed Responses SSE events.
This proves CLI/log compatibility, not autonomous model or sandbox behavior.
"""

import argparse
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import subprocess
import threading


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--codex", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=False)
    binary = args.codex.resolve(strict=True)
    records = []
    mode = "success"
    received = threading.Event()
    release = threading.Event()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            records.append({"mode": mode, "path": self.path, "model": body.get("model"),
                            "reasoning": body.get("reasoning"), "authorization_present": bool(self.headers.get("Authorization"))})
            received.set()
            if mode == "failure":
                data = json.dumps({"error": {"message": "fixture provider rejected request", "type": "invalid_request_error"}}).encode()
                self.send_response(400)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)
                return
            if mode == "interrupted":
                release.wait(30)
                return
            message = {"id": "msg_fixture", "type": "message", "role": "assistant", "status": "completed",
                       "content": [{"type": "output_text", "text": "fixture-ok", "annotations": []}]}
            response = {"id": "resp_fixture", "object": "response", "status": "completed", "model": "fixture-model",
                        "output": [message], "usage": {"input_tokens": 120, "output_tokens": 7, "total_tokens": 127,
                        "input_tokens_details": {"cached_tokens": 20}, "output_tokens_details": {"reasoning_tokens": 0}}}
            events = [{"type": "response.created", "response": {**response, "status": "in_progress", "output": []}},
                      {"type": "response.output_item.added", "output_index": 0, "item": message},
                      {"type": "response.output_text.delta", "item_id": "msg_fixture", "output_index": 0,
                       "content_index": 0, "delta": "fixture-ok"},
                      {"type": "response.output_item.done", "output_index": 0, "item": message},
                      {"type": "response.completed", "response": response}]
            data = "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events).encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    env = {k: v for k, v in os.environ.items() if k.upper() in {"PATH", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "PATHEXT"}}
    version_home = output / "version-home"
    version_home.mkdir()
    env["CODEX_HOME"] = str(version_home)
    version = subprocess.check_output([str(binary), "--version"], env=env, text=True).strip()
    if version != "codex-cli 0.157.1":
        raise ValueError("review a changed CLI version before capturing")
    results = []
    try:
        for mode in ("success", "failure", "interrupted"):
            case = output / mode
            workspace, home = case / "workspace", case / "home"
            workspace.mkdir(parents=True)
            home.mkdir()
            case_env = {**env, "CODEX_HOME": str(home), "NO_PROXY": "127.0.0.1,localhost"}
            base = f"http://127.0.0.1:{server.server_port}"
            provider = '{name="fixture",base_url="' + base + '",wire_api="responses",requires_openai_auth=false,request_max_retries=0,stream_max_retries=0,supports_websockets=false}'
            argv = [str(binary), "exec", "--json", "--ignore-user-config", "--skip-git-repo-check", "--sandbox", "read-only",
                    "-c", 'approval_policy="never"', "-c", 'model_provider="fixture"',
                    "-c", "model_providers.fixture=" + provider, "-c", 'model_reasoning_effort="high"',
                    "-c", 'web_search="disabled"', "-c", "analytics.enabled=false", "-c", "feedback.enabled=false",
                    "--model", "fixture-model", "--", "Reply exactly fixture-ok. Do not use tools."]
            received.clear()
            release.clear()
            with (case / "stdout.jsonl").open("wb") as stdout, (case / "stderr.txt").open("wb") as stderr:
                process = subprocess.Popen(argv, cwd=workspace, env=case_env, stdin=subprocess.DEVNULL, stdout=stdout, stderr=stderr)
                try:
                    if mode == "interrupted":
                        if not received.wait(25):
                            raise RuntimeError("CLI did not reach local provider")
                        if process.poll() is not None:
                            raise RuntimeError("CLI exited before the interruption barrier")
                        process.kill()
                    code = process.wait(timeout=35)
                finally:
                    if process.poll() is None:
                        process.kill()
                        process.wait(timeout=5)
                    release.set()
            results.append({"case": mode, "exit_code": code, "argv": ["codex", *argv[1:]],
                            "source_kind": "native_cli_stub_provider", "real_model": False,
                            "kill_after_request_accepted": mode == "interrupted",
                            "interruption": "controller_process_kill" if mode == "interrupted" else None})
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
    record = {"schema": "acp-agent-capture/1", "version": version,
              "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
              "requests": records, "cases": results}
    (output / "capture.json").write_text(json.dumps(record, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({"version": version, "cases": [{"case": r["case"], "exit_code": r["exit_code"]} for r in results],
                      "local_requests": len(records)}))


if __name__ == "__main__":
    main()
