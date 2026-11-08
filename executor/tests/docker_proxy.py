"""Test-only Unix HTTP relay: hold an accepted create beyond creator death.

The proxy lives in the host test process, outside the supervisor cgroup. It
forwards the actual Docker request on explicit release, even if the original
client has died. No host daemon is stopped or reconfigured.
"""

from http.server import BaseHTTPRequestHandler
import os
from pathlib import Path
import select
import socket
import socketserver
import threading
from urllib.parse import parse_qs, urlsplit

from acp_executor.evidence import atomic_json


class DelayedCreateProxy:
    def __init__(self, path: Path, evidence: Path):
        self.path, self.evidence = path, evidence
        self.target = None
        self.reached = threading.Event()
        self.release = threading.Event()
        self.completed = threading.Event()
        self.error = None
        owner = self

        class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
            daemon_threads = True

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def relay(self):
                delayed = False
                upstream = None
                try:
                    if self.headers.get("Transfer-Encoding"):
                        raise RuntimeError("chunked request is outside this fixture proxy")
                    data = self.rfile.read(int(self.headers.get("Content-Length", "0")))
                    parsed = urlsplit(self.path)
                    delayed = (parsed.path.endswith("/containers/create") and
                               parse_qs(parsed.query).get("name") == [owner.target])
                    if delayed:
                        atomic_json(owner.evidence / "create-accepted.json", {"container": owner.target})
                        owner.reached.set()
                        if not owner.release.wait(120):
                            raise TimeoutError("delayed create was not explicitly released")
                    upstream = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                    upstream.settimeout(30)
                    upstream.connect("/var/run/docker.sock")
                    upgrade = self.headers.get("Upgrade") is not None
                    headers = [(k, v) for k, v in self.headers.items() if k.lower() != "connection"]
                    headers.append(("Connection", "Upgrade" if upgrade else "close"))
                    request = self.raw_requestline + b"".join(f"{k}: {v}\r\n".encode() for k, v in headers)
                    upstream.sendall(request + b"\r\n" + data)
                    # Read just the response header first. Preserve any bytes
                    # already received after it, including Docker's exec stream.
                    response = b""
                    while b"\r\n\r\n" not in response:
                        chunk = upstream.recv(65536)
                        if not chunk:
                            raise RuntimeError("Docker closed before response headers")
                        response += chunk
                    client_alive = True
                    try:
                        self.connection.sendall(response)
                    except (BrokenPipeError, ConnectionResetError):
                        client_alive = False
                    if delayed:
                        atomic_json(owner.evidence / "create-returned.json",
                                    {"status": response.split(b"\r\n", 1)[0].decode()})
                        owner.completed.set()
                    sockets = [upstream]
                    if upgrade and b" 101 " in response.split(b"\r\n", 1)[0] and client_alive:
                        sockets.append(self.connection)
                    while sockets:
                        readable, _, _ = select.select(sockets, [], [], 30)
                        if not readable:
                            break
                        for source in readable:
                            chunk = source.recv(65536)
                            if not chunk:
                                return
                            destination = self.connection if source is upstream else upstream
                            try:
                                destination.sendall(chunk)
                            except (BrokenPipeError, ConnectionResetError):
                                if source is upstream:
                                    client_alive = False
                                else:
                                    return
                except Exception as exc:
                    if delayed:
                        owner.error = str(exc)
                        owner.completed.set()
                finally:
                    if upstream:
                        upstream.close()
                    self.close_connection = True

            do_GET = do_POST = do_PUT = do_DELETE = do_HEAD = relay

        self.server = Server(str(path), Handler)
        os.chmod(path, 0o660)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *args):
        # Release accepted work before shutting down, so teardown can discover
        # and stop it. A test failure must not silently discard the late RPC.
        self.release.set()
        if self.reached.is_set():
            self.completed.wait(30)
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)
        self.path.unlink()


if __name__ == "__main__":
    import argparse
    import time
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--socket",type=Path,required=True)
    parser.add_argument("--evidence",type=Path,required=True)
    parser.add_argument("--target",required=True)
    args=parser.parse_args()
    args.evidence.mkdir(parents=True,exist_ok=True)
    with DelayedCreateProxy(args.socket,args.evidence) as proxy:
        proxy.target=args.target
        atomic_json(args.evidence/"ready.json",{"ready":True})
        while not (args.evidence/"stop.json").exists():
            if (args.evidence/"release.json").exists():
                proxy.release.set()
            time.sleep(.05)
