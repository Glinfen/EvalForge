"""Download only the locked Linux Codex package; never run npm install scripts."""
import argparse
import base64
import hashlib
import json
from pathlib import Path
import tarfile
import urllib.request

ROOT = Path(__file__).resolve().parents[1]


def prepare(output, lock_path=ROOT / "executor/codex.lock.json"):
    lock = json.loads(lock_path.read_text("utf-8"))
    output = output / ("codex-" + lock["version"])
    output.mkdir(parents=True, exist_ok=True)
    package = output / "codex.tgz"
    if not package.exists():
        partial = output / "codex.download"
        with urllib.request.urlopen(lock["package_url"], timeout=120) as response, partial.open("xb") as target:
            count = 0
            while chunk := response.read(1024 * 1024):
                count += len(chunk)
                if count > 512 * 1024 * 1024:
                    raise ValueError("package exceeds bound")
                target.write(chunk)
        partial.rename(package)
    with package.open("rb") as handle:
        if hashlib.file_digest(handle, "sha256").hexdigest() != lock["package_sha256"]:
            raise ValueError("package digest mismatch")
    with package.open("rb") as handle:
        sri = "sha512-" + base64.b64encode(hashlib.file_digest(handle, "sha512").digest()).decode()
    if sri != lock["package_integrity"]:
        raise ValueError("npm integrity mismatch")
    with tarfile.open(package) as archive:
        for entry in lock["files"]:
            relative = Path(entry["name"])
            if relative.is_absolute() or ".." in relative.parts or "\\" in entry["name"]:
                raise ValueError("unregistered executable")
            member = archive.getmember(entry["archive_path"])
            if not member.isfile() or member.size != entry["bytes"]:
                raise ValueError("invalid executable member")
            raw = archive.extractfile(member).read()
            if hashlib.sha256(raw).hexdigest() != entry["sha256"]:
                raise ValueError("executable digest mismatch")
            path = output / "runtime" / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(raw)
            path.chmod(0o755)
    (output / "runtime/SHA256SUMS").write_text("".join(f"{e['sha256']}  {e['name']}\n" for e in lock["files"]))
    print(json.dumps({"version": lock["version"], "platform": lock["platform"], "verified": True}))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=ROOT / "build/agent-tools")
    prepare(parser.parse_args().output)
