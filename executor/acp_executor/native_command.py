"""Worker-side command entry point and controller-side streaming client for native trials."""
import json
import os
from pathlib import Path
import socket
import struct
import sys

ENDPOINT = "/logs/agent/.acp-native-command.sock"
HEADER = struct.Struct("!cI")
MAX_REQUEST = 128 * 1024
CHUNK = 64 * 1024


def decode_request(data, workspace):
    if len(data) > MAX_REQUEST:
        raise ValueError("native command request is too large")
    request = json.loads(data)
    if not isinstance(request, dict) or set(request) != {"argv", "cwd", "timeout"}:
        raise ValueError("invalid native command request")
    argv, cwd, timeout = request["argv"], request["cwd"], request["timeout"]
    if (not isinstance(argv, list) or not argv or not argv[0] or len(argv) > 4096
            or any(not isinstance(arg, str) or "\0" in arg for arg in argv)
            or type(timeout) not in (int, float) or not 0 < timeout <= 86400):
        raise ValueError("invalid native command or deadline")
    if not isinstance(cwd, str) or "\0" in cwd or not Path(cwd).is_absolute():
        raise ValueError("invalid native command cwd")
    if ".." in Path(cwd).parts or not Path(cwd).is_relative_to(workspace):
        raise ValueError("native command cwd is outside the checkout")
    return request


def client(timeout, argv):
    data = json.dumps({"argv": argv, "cwd": os.getcwd(), "timeout": timeout}).encode()
    if len(data) > MAX_REQUEST:
        raise ValueError("native command request is too large")
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as peer:
        peer.connect(ENDPOINT)
        peer.sendall(struct.pack("!I", len(data)) + data)
        with peer.makefile("rb") as stream:
            while True:
                header = stream.read(HEADER.size)
                if len(header) != HEADER.size:
                    raise RuntimeError("native command channel closed before exit")
                kind, size = HEADER.unpack(header)
                if size > CHUNK:
                    raise ValueError("invalid native command frame")
                payload = stream.read(size)
                if len(payload) != size:
                    raise RuntimeError("incomplete native command frame")
                if kind == b"X" and size == 1:
                    return payload[0]
                if kind not in (b"O", b"E"):
                    raise ValueError("invalid native command frame type")
                output = sys.stdout.buffer if kind == b"O" else sys.stderr.buffer
                output.write(payload)
                output.flush()


def workload():
    # The tool container has a fresh PID namespace for each invocation. Docker
    # terminates its remaining processes when this command exits.
    workspace = Path.cwd()
    request = decode_request(sys.stdin.buffer.readline(MAX_REQUEST + 1), workspace)
    cwd = Path(request["cwd"]).resolve(strict=True)
    if not cwd.is_relative_to(workspace):
        raise ValueError("native command cwd resolved outside the checkout")
    home = Path("/tmp/acp-home")
    home.mkdir(mode=0o700, exist_ok=True)
    env_names = ("PATH", "LD_LIBRARY_PATH", "JAVA_HOME", "GOROOT", "GOPATH", "GOMODCACHE", "GOCACHE",
                 "RUSTUP_HOME", "CARGO_HOME", "VIRTUAL_ENV", "PNPM_HOME", "NODE_PATH")
    env = {k: os.environ[k] for k in env_names if k in os.environ}
    env.update(HOME=str(home), TMPDIR="/tmp", LC_ALL="C.UTF-8",
               PYTHONDONTWRITEBYTECODE="1", GIT_OPTIONAL_LOCKS="0")
    if Path("/opt/acp/gradle-cache-prepared").is_file():
        env["GRADLE_USER_HOME"] = str(home / "gradle")
    if "LD_LIBRARY_PATH" in env:
        env["LD_LIBRARY_PATH"] = ":".join(p for p in env["LD_LIBRARY_PATH"].split(":")
                                          if p in {"/opt/acp/native-runtime-libs", "/opt/acp/python/lib"})
    os.environ.clear()
    os.environ.update(env)
    from patchloop_tool import apply_filesystem, restrict_process
    apply_filesystem(workspace, home, "tools")
    restrict_process(local_ipc=True)
    os.chdir(cwd)
    os.execvpe(request["argv"][0], request["argv"], env)


if __name__ == "__main__":
    # -I -S keeps the checkout and site customizations out of both entry points.
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    if sys.argv[1:] == ["workload"]:
        workload()
    elif len(sys.argv) >= 4 and sys.argv[1] == "client":
        sys.exit(client(float(sys.argv[2]), sys.argv[3:]))
    else:
        raise ValueError("unknown native command invocation")
