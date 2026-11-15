"""Prepare only the reviewed upstream benchmark entry points and sandbox binding."""
import argparse
import hashlib
import json
from pathlib import Path
import urllib.request

ROOT = Path(__file__).resolve().parents[1]


def verified_bundle_files(root):
    """Return only the locked upstream files for a self-contained build archive."""
    bundle = root / "build/agent-tools/patchloop-eval"
    lock = json.loads((root / "executor/patchloop-eval.lock.json").read_bytes())
    files = []
    for name, checksum in {**lock["benchmarks"], lock["wheel"]: lock["wheel_sha256"]}.items():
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
    for name, expected in lock["benchmarks"].items():
        target = output / name
        original = source / "benchmarks" / name if source else target
        if not original.is_file():
            raise ValueError("supply the reviewed PatchLoop checkout with --patchloop-eval-source")
        raw = original.read_bytes()
        if hashlib.sha256(raw).hexdigest() != expected:
            raise ValueError("PatchLoop benchmark source differs: " + name)
        if original != target:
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
