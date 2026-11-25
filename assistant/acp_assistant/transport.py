"""Bridge the SDK's local HTTP client to the gateway socket in a networkless container."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
import httpx


@contextmanager
def gateway(path):
    with httpx.Client(
        transport=httpx.HTTPTransport(uds=path, retries=0), timeout=120, trust_env=False
    ) as client:

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, fmt, *args):
                pass

            def do_POST(self):
                if self.path != "/v1/chat/completions":
                    self.send_error(404)
                    return
                size = int(self.headers.get("Content-Length", "0"))
                if not 0 < size <= 8 * 1024 * 1024:
                    self.send_error(413)
                    return
                try:
                    reply = client.post(
                        "http://meter" + self.path,
                        content=self.rfile.read(size),
                        headers={
                            "Content-Type": "application/json",
                            "Authorization": self.headers.get("Authorization", ""),
                        },
                    )
                except httpx.HTTPError:
                    self.send_error(502)
                    return
                self.send_response(reply.status_code)
                self.send_header(
                    "Content-Type",
                    reply.headers.get("Content-Type", "application/json"),
                )
                self.send_header("Content-Length", str(len(reply.content)))
                self.end_headers()
                self.wfile.write(reply.content)

        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            thread = Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                yield f"http://127.0.0.1:{server.server_port}/v1"
            finally:
                server.shutdown()
                thread.join()
