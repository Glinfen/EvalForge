"""Check an EvalForge Linux deployment using read-only filesystem and image probes."""
import argparse
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess


def command(*args):
    p = subprocess.run(args, capture_output=True, text=True, timeout=15)
    if p.returncode:
        raise ValueError(f"{args[0]} {args[1]} check failed")
    return p.stdout.strip()


def web_image_check(image):
    # Only a read-only, networkless process, no data/socket/credentials mounted.
    if not image:
        return False
    command("docker", "image", "inspect", "--format", "{{.Id}}", image)
    result = subprocess.run(["docker", "run", "--rm", "--read-only", "--network", "none",
        "--label", "acp.preflight=ui", "--entrypoint", "healthcheck", image, "--check-web"],
        capture_output=True, text=True, timeout=15)
    return result.returncode == 0 and result.stdout.strip() == "ui_prepared"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--env-file", type=Path, help="read a literal KEY=value configuration file without shell expansion")
    parser.add_argument("--allow-running", action="store_true", help="permit an occupied API port when checking an existing deployment")
    args = parser.parse_args()
    if args.env_file:
        for line in args.env_file.read_text().splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            name, separator, value = line.partition("=")
            if not separator or not re.fullmatch(r"[A-Z][A-Z0-9_]*", name):
                raise ValueError("invalid literal environment file")
            if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
                value = value[1:-1]
            os.environ.setdefault(name, value)
    if os.name != "posix" or not Path("/var/run/docker.sock").is_socket():
        raise ValueError("run on the Linux Docker server")
    root = Path(os.environ.get("ACP_DATA_ROOT", ""))
    if not root.is_absolute() or str(root) != os.environ.get("ACP_DATA_ROOT") or root.resolve() != root or not root.is_dir():
        raise ValueError("ACP_DATA_ROOT must be an existing clean absolute path without symlinks")
    root.relative_to("/data/agent-control-plane")
    info = root.stat()
    if info.st_uid != 10001 or stat.S_IMODE(info.st_mode) & 0o700 != 0o700:
        raise ValueError("data root must be owned and writable/readable by service UID 10001")
    # All parents must be searchable by the service UID.
    for parent in root.parents:
        mode = parent.stat()
        bits = mode.st_mode >> (6 if mode.st_uid == 10001 else 3 if mode.st_gid == 10001 else 0)
        if not bits & 1:
            raise ValueError("a data-root parent is not searchable by service UID 10001")
    gid = Path("/var/run/docker.sock").stat().st_gid
    if os.environ.get("ACP_DOCKER_GID") != str(gid):
        raise ValueError("ACP_DOCKER_GID does not match the Docker socket")
    deployment = os.environ.get("ACP_DEPLOYMENT_ID", "mvp")
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,47}", deployment):
        raise ValueError("invalid deployment identifier")
    for name in ("ACP_API_TOKEN", "ACP_DATABASE_URL", "ACP_POSTGRES_PASSWORD"):
        if not os.environ.get(name) or "CHANGE_ME" in os.environ[name]:
            raise ValueError(f"{name} must be configured")
    image = os.environ.get("ACP_RUNNER_IMAGE", "")
    if not re.fullmatch(r"(sha256:[0-9a-f]{64}|\S+@sha256:[0-9a-f]{64})", image):
        raise ValueError("ACP_RUNNER_IMAGE must be a fixed image ID/digest")
    command("docker", "image", "inspect", "--format", "{{.Id}}", image)
    ui_prepared = web_image_check(os.environ.get("ACP_API_IMAGE", "acp-api:mvp"))
    port = int(os.environ.get("ACP_API_PORT", "18080"))
    if not 1024 <= port <= 65535:
        raise ValueError("ACP_API_PORT must be an unprivileged TCP port")
    listeners = command("ss", "-ltnH")
    occupied = any(line.split()[3].rsplit(":", 1)[-1] == str(port) for line in listeners.splitlines() if len(line.split()) >= 4)
    if occupied and not args.allow_running:
        raise ValueError("API port is occupied; choose another port")
    free = shutil.disk_usage(root).free
    if free < 1024**3:
        raise ValueError("less than 1 GiB free under the data root")
    print(json.dumps({"uid": os.getuid(), "docker": command("docker", "version", "--format", "{{.Server.Version}}"),
                      "compose": command("docker", "compose", "version", "--short"), "data_root": str(root),
                      "data_uid": info.st_uid, "docker_gid": gid, "api_port": port, "port_occupied": occupied,
                      "free_bytes": free, "deployment_id": deployment, "ui_prepared": ui_prepared,
                      "status": "passed" if ui_prepared else "ui_not_prepared"}, indent=2))
    if not ui_prepared:
        raise SystemExit(1)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, subprocess.SubprocessError):
        # No environment values or subprocess stderr can reach the console.
        raise SystemExit("preflight failed: check server prerequisites, data-root ownership, port and required configuration")
