"""Prepare native dependency inputs at image build and the checkout before agent setup."""
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys

UID = 10001
DESTINATION = Path("/tmp/acp-home/gradle")
MARKER = Path("/opt/acp/gradle-cache-prepared")


def seed_gradle():
    roots = [Path(os.environ.get("GRADLE_USER_HOME") or "/root/.gradle"), Path("/root/.gradle")]
    for root in dict.fromkeys(roots):
        if not root.is_absolute() or root.resolve() != root or not root.is_dir():
            continue
        # Gradle's dependency artefacts/metadata and wrapper distributions.
        # Do not copy the root user's properties, init scripts or daemon state.
        selected = [root / "caches/modules-2", root / "wrapper/dists"]
        for tree in selected:
            if not tree.is_dir() or tree.resolve() != tree:
                continue
            for base, dirs, files in os.walk(tree):
                base = Path(base)
                dirs[:] = [d for d in dirs if not (base / d).is_symlink()
                           and (base != root / "caches/modules-2" or d == "files-2.1" or d.startswith("metadata-"))]
                target = DESTINATION / base.relative_to(root)
                target.mkdir(parents=True, exist_ok=True)
                for name in files:
                    source = base / name
                    mode = source.lstat().st_mode
                    if (not stat.S_ISREG(mode) or name.endswith((".lock", ".lck", ".part"))
                            or name in {"gradle.properties", "gc.properties"}):
                        continue
                    dest = target / name
                    shutil.copyfile(source, dest, follow_symlinks=False)
                    dest.chmod(0o755 if mode & 0o111 else 0o644)
        if DESTINATION.exists():
            for base, dirs, files in os.walk(DESTINATION):
                for name in files:
                    os.chown(Path(base) / name, UID, UID)
                os.chown(base, UID, UID)
            MARKER.touch(mode=0o444, exist_ok=False)
            return


def own_tracked(workspace, user):
    import pwd
    account = user.split(":", 1)[0]
    uid = int(account) if account.isdecimal() else pwd.getpwnam(account).pw_uid
    root = Path(workspace)
    if not root.is_absolute() or root.resolve(strict=True) != root or not root.is_dir():
        raise ValueError("invalid checkout")
    # Docker has populated a fresh per-trial filesystem. Preserve image-only
    # caches and the verifier's user. Only tracked material needs chmod rights.
    if not (root / ".git").exists():
        return
    names = subprocess.check_output(["git", "-c", "safe.directory=" + str(root), "-C", str(root), "ls-files", "-z"])
    for name in names.split(b"\0"):
        if not name:
            continue
        path = root / os.fsdecode(name)
        if not path.parent.resolve().is_relative_to(root):
            raise ValueError("tracked path leaves the native checkout")
        if path.is_file() and not path.is_symlink() and path.stat().st_uid != uid:
            os.chown(path, uid, -1, follow_symlinks=False)


if __name__ == "__main__":
    if sys.argv[1:] == ["seed-gradle"]:
        seed_gradle()
    elif len(sys.argv) == 4 and sys.argv[1] == "own-tracked":
        own_tracked(sys.argv[2], sys.argv[3])
    else:
        raise ValueError("unknown preparation operation")
