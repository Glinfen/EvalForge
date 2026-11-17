"""Prepare the pinned upstream runtime, benchmark entry points and sandbox wheel."""
import argparse
import hashlib
import io
import json
from pathlib import Path
import subprocess
import tarfile
import urllib.request

ROOT = Path(__file__).resolve().parents[1]


def runtime_archive(checkout, commit):
    """Read committed package inputs, independent of checkout edits and tar metadata."""
    raw = subprocess.check_output(["git", "-C", str(checkout), "-c", "core.autocrlf=false",
        "archive", "--format=tar", commit, "--", "src/patchloop", "pyproject.toml", "README.md"])
    result = io.BytesIO()
    with tarfile.open(fileobj=io.BytesIO(raw)) as src, tarfile.open(fileobj=result, mode="w") as dst:
        for member in sorted(src, key=lambda m: m.name):
            if member.isdir():
                continue
            if (not member.isfile() or Path(member.name).is_absolute() or ".." in Path(member.name).parts
                    or not (member.name.startswith("src/patchloop/") or member.name in {"pyproject.toml", "README.md"})):
                raise ValueError("unexpected committed PatchLoop package input")
            entry = tarfile.TarInfo(member.name)
            entry.size = member.size
            dst.addfile(entry, src.extractfile(member))
    return result.getvalue()


def verified_bundle_files(root):
    """Return only the locked upstream files for a self-contained build archive."""
    bundle = root / "build/agent-tools/patchloop-eval"
    lock = json.loads((root / "executor/patchloop-eval.lock.json").read_bytes())
    files = []
    checksums = {**lock["benchmarks"], lock["wheel"]: lock["wheel_sha256"]}
    if lock.get("adapter") != "acp-patchloop-eval-1" or "runtime" in lock:
        checksums[lock["runtime"]] = lock["runtime_sha256"]
    for name, checksum in checksums.items():
        if Path(name).name != name:
            raise ValueError("invalid PatchLoop bundle filename")
        path = bundle / name
        if path.resolve() != path.absolute() or not path.is_file() or hashlib.sha256(path.read_bytes()).hexdigest() != checksum:
            raise ValueError("missing or changed PatchLoop evaluation dependency: " + name)
        files.append(path.relative_to(root).as_posix())
    return files


def prepare(source=None, output=ROOT / "build/agent-tools/patchloop-eval"):
    lock = json.loads((ROOT / "executor/patchloop-eval.lock.json").read_bytes())
    output.mkdir(parents=True, exist_ok=True)
    for name, expected in {**lock["benchmarks"], lock["runtime"]: lock["runtime_sha256"]}.items():
        target = output / name
        if source is None:
            if not target.is_file():
                raise ValueError("supply the pinned Git checkout with --patchloop-eval-source")
            raw = target.read_bytes()
        elif name == lock["runtime"]:
            raw = runtime_archive(source, lock["upstream_commit"])
        else:
            raw = subprocess.check_output(["git", "-C", str(source), "show", lock["upstream_commit"] + ":benchmarks/" + name])
        if hashlib.sha256(raw).hexdigest() != expected:
            raise ValueError("PatchLoop benchmark source differs: " + name)
        if source is not None:
            target.write_bytes(raw)
    wheel = output / lock["wheel"]
    if wheel.exists():
        raw = wheel.read_bytes()
    else:
        with urllib.request.urlopen(lock["wheel_url"], timeout=30) as response:
            raw = response.read(128 * 1024)
    if hashlib.sha256(raw).hexdigest() != lock["wheel_sha256"]:
        raise ValueError("sandbox package checksum differs")
    if not wheel.exists():
        wheel.write_bytes(raw)
    return lock


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--patchloop-eval-source", type=Path, required=True)
    print(prepare(parser.parse_args().patchloop_eval_source)["adapter"])
