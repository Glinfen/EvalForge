"""Apply the evaluation tool policy before executing the exact approved argv."""
import ctypes
import errno
import os
from pathlib import Path
import sys


def restrict_process():
    # Landlock ABI 4 does not mediate chmod, signals, or all socket families.
    # Keep metadata and sibling processes private even when the task owns its checkout.
    lib = ctypes.CDLL("libseccomp.so.2")
    lib.seccomp_init.argtypes = [ctypes.c_uint32]
    lib.seccomp_init.restype = ctypes.c_void_p
    lib.seccomp_rule_add.argtypes = [ctypes.c_void_p, ctypes.c_uint32, ctypes.c_int, ctypes.c_uint]
    lib.seccomp_syscall_resolve_name.argtypes = [ctypes.c_char_p]
    lib.seccomp_load.argtypes = lib.seccomp_release.argtypes = [ctypes.c_void_p]
    rules = lib.seccomp_init(0x7fff0000)  # SCMP_ACT_ALLOW
    if not rules:
        raise RuntimeError("tool syscall policy unavailable")
    try:
        for name in ("socket", "socketcall", "io_uring_setup", "ptrace", "process_vm_readv",
                     "process_vm_writev", "pidfd_getfd", "pidfd_send_signal", "kill", "tkill", "tgkill",
                     "chmod", "fchmod", "fchmodat", "fchmodat2", "chown", "fchown", "lchown", "fchownat",
                     "utime", "utimes", "utimensat", "futimesat", "setxattr", "lsetxattr", "fsetxattr",
                     "removexattr", "lremovexattr", "fremovexattr"):
            number = lib.seccomp_syscall_resolve_name(name.encode())
            if number >= 0 and lib.seccomp_rule_add(rules, 0x00050000 | errno.EPERM, number, 0):
                raise RuntimeError("tool syscall rule unavailable")
        if lib.seccomp_load(rules):
            raise RuntimeError("tool syscall policy failed")
    finally:
        lib.seccomp_release(rules)


def main():
    wheel = Path(__file__).with_name("patchloop-eval") / "landlockpy-0.2.1-py3-none-any.whl"
    sys.path.insert(0, str(wheel))
    from landlockpy import AccessFS, Ruleset, abi_version
    if abi_version() < 4:
        raise RuntimeError("evaluation requires Landlock ABI 4 or later")
    repository, scratch = Path(sys.argv[1]), Path(sys.argv[2])
    mode = sys.argv[3]
    if mode not in {"native", "fixture"}:
        raise ValueError("unknown evaluation tool mode")
    read = AccessFS.READ_FILE | AccessFS.READ_DIR | AccessFS.EXECUTE
    write = (AccessFS.WRITE_FILE | AccessFS.TRUNCATE | AccessFS.MAKE_REG | AccessFS.MAKE_DIR
             | AccessFS.MAKE_SYM | AccessFS.REMOVE_FILE | AccessFS.REMOVE_DIR | AccessFS.REFER)
    with Ruleset() as rules:
        for name in ("/usr", "/bin", "/lib", "/lib64", "/etc", "/opt/acp/venv",
                     "/opt/acp/python", "/opt/acp/codex/codex-path"):
            if Path(name).is_dir():
                rules.allow_path(name, read)
        if mode == "native":
            # Only the checkout and disposable temp tree are writable. The
            # controller's policy, provider config and journal live in neither.
            rules.allow_path(repository, read | write)
            rules.allow_path("/tmp", read | write)
            for name in ("JAVA_HOME", "GOROOT", "RUSTUP_HOME", "CARGO_HOME", "VIRTUAL_ENV"):
                if name in os.environ:
                    root = Path(os.environ[name]).resolve()
                    if root.is_dir() and root.is_relative_to("/opt") and not root.is_relative_to("/opt/acp") and root != Path("/opt"):
                        rules.allow_path(root, read)
        else:
            rules.allow_path(repository, read)
            if Path("/OpenJarvis/.venv").is_dir():
                rules.allow_path("/OpenJarvis/.venv", read)
        for name in ("/dev/urandom", "/dev/random"):
            rules.allow_path(name, AccessFS.READ_FILE)
        rules.allow_path("/dev/null", AccessFS.READ_FILE | AccessFS.WRITE_FILE)
        rules.allow_path(scratch, read | write)
        rules.restrict()
    restrict_process()
    # Project dependencies may be installed against the image's original
    # checkout. Python tools must test the submitted workspace's src layout.
    source = repository / "src"
    if mode == "fixture" and source.is_dir() and not source.is_symlink():
        os.environ["PYTHONPATH"] = str(source)
    os.execvpe(sys.argv[4], sys.argv[4:], os.environ)


if __name__ == "__main__":
    main()
