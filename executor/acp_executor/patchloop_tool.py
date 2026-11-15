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
    read = AccessFS.READ_FILE | AccessFS.READ_DIR | AccessFS.EXECUTE
    with Ruleset() as rules:
        for name in ("/usr", "/bin", "/lib", "/lib64", "/etc", "/opt/acp/venv",
                     "/opt/acp/codex/codex-path", "/OpenJarvis/.venv", repository):
            if Path(name).is_dir():
                rules.allow_path(name, read)
        for name in ("/dev/urandom", "/dev/random"):
            rules.allow_path(name, AccessFS.READ_FILE)
        rules.allow_path("/dev/null", AccessFS.READ_FILE | AccessFS.WRITE_FILE)
        rules.allow_path(scratch, read | AccessFS.WRITE_FILE | AccessFS.TRUNCATE | AccessFS.MAKE_REG
                         | AccessFS.MAKE_DIR | AccessFS.REMOVE_FILE | AccessFS.REMOVE_DIR | AccessFS.REFER)
        rules.restrict()
    restrict_process()
    os.execvpe(sys.argv[3], sys.argv[3:], os.environ)


if __name__ == "__main__":
    main()
