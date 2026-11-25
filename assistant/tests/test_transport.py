import socket
import socketserver
from http.server import BaseHTTPRequestHandler
from threading import Thread

import httpx
import pytest

from acp_assistant.transport import gateway


@pytest.mark.skipif(
    not hasattr(socket, "AF_UNIX"), reason="requires Unix domain sockets"
)
def test_networkless_gateway_only_forwards_the_scoped_chat_route(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    received = []

    class Peer(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            received.append(
                (
                    self.path,
                    self.headers.get("Authorization"),
                    self.rfile.read(int(self.headers["Content-Length"])),
                )
            )
            self.send_response(200)
            self.send_header("Content-Length", "2")
            self.end_headers()
            self.wfile.write(b"{}")

    # Windows exposes AF_UNIX without socketserver.UnixStreamServer in some builds.
    class UnixServer(socketserver.TCPServer):
        address_family = socket.AF_UNIX

    name = "gateway.sock"
    with UnixServer(name, Peer) as upstream:
        thread = Thread(target=upstream.serve_forever, daemon=True)
        thread.start()
        try:
            with gateway(name) as base, httpx.Client(trust_env=False) as client:
                assert (
                    client.post(
                        base + "/chat/completions",
                        headers={"Authorization": "Bearer fixture"},
                        content=b"{}",
                    ).status_code
                    == 200
                )
                assert (
                    client.post(base + "/responses", content=b"{}").status_code == 404
                )
        finally:
            upstream.shutdown()
            thread.join()
    assert received == [("/v1/chat/completions", "Bearer fixture", b"{}")]
