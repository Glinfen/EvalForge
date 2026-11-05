"""Export/import the already reviewed PatchLoop dependency without changing it."""
import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import shutil
import tarfile
import tempfile
import urllib.request
from verify_patchloop_source import verify

ROOT = Path(__file__).resolve().parents[1]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("export", "import"))
    parser.add_argument("--file", type=Path, default=ROOT / "build/patchloop-dependency.tar.gz")
    args = parser.parse_args()
    expected = json.loads((ROOT / "datasets/mvp/source.json").read_text())
    if args.action == "export":
        verify(ROOT / "build/patchloop-source")
        lock = json.loads((ROOT / "build/runner-source.lock.json").read_text())
        if lock["source_sha256"] != expected["source_sha256"] or lock["manifest_sha256"] != expected["manifest_sha256"]:
            raise SystemExit("prepared source is not the registered dependency")
        with tarfile.open(args.file, "w:gz") as archive:
            archive.add(ROOT / "build/runner-source.lock.json", arcname="runner-source.lock.json")
            for entry in lock["files"]:
                archive.add(ROOT / "build/patchloop-source" / entry["path"], arcname="patchloop-source/" + entry["path"], recursive=False)
        print(json.dumps({"file": str(args.file), "bytes": args.file.stat().st_size, "sha256": hashlib.sha256(args.file.read_bytes()).hexdigest(), "source_sha256": lock["source_sha256"]}))
        return
    args.file.parent.mkdir(parents=True, exist_ok=True)
    if not args.file.exists():
        url = os.environ.get("ACP_PATCHLOOP_SOURCE_URL", "")
        if not url.startswith("https://"):
            raise SystemExit("provide the reviewed bundle locally or configure ACP_PATCHLOOP_SOURCE_URL (HTTPS)")
        try:
            with urllib.request.urlopen(url, timeout=60) as response:
                data = response.read(32 * 1024 * 1024 + 1)
        except Exception:
            raise SystemExit("dependency download failed; URL/credentials omitted") from None
        if len(data) > 32 * 1024 * 1024:
            raise SystemExit("dependency archive exceeds limit")
        args.file.write_bytes(data)
    stage = Path(tempfile.mkdtemp(prefix="dependency-import-", dir=ROOT / "build"))
    try:
        with tarfile.open(args.file) as archive:
            members = archive.getmembers()
            if len(members) > 2000 or sum(m.size for m in members) > 64 * 1024 * 1024:
                raise SystemExit("dependency contents exceed limit")
            for member in members:
                p = PurePosixPath(member.name)
                if not member.isfile() or p.is_absolute() or ".." in p.parts or "\\" in member.name or ":" in member.name or p.parts[0] not in {"patchloop-source", "runner-source.lock.json"}:
                    raise SystemExit("unsafe dependency archive member")
            archive.extractall(stage, filter="data")
        lock = json.loads((stage / "runner-source.lock.json").read_text())
        if lock["source_sha256"] != expected["source_sha256"] or lock["manifest_sha256"] != expected["manifest_sha256"]:
            raise SystemExit("dependency fingerprint differs from the registered source")
        verify(stage / "patchloop-source")
        target = ROOT / "build/patchloop-source"
        if target.exists():
            verify(target)
            if json.loads((target.parent / "runner-source.lock.json").read_text()) != lock:
                raise SystemExit("existing prepared source differs; use a fresh workspace")
        else:
            (stage / "patchloop-source").rename(target)
            (ROOT / "build/runner-source.lock.json").write_text(json.dumps(lock, indent=2) + "\n")
    finally:
        shutil.rmtree(stage)  # only the directory allocated by this invocation


if __name__ == "__main__":
    main()
