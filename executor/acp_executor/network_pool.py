"""Reserve private Docker subnets for a Harbor owner until its resources are removed."""
from contextlib import contextmanager
from ipaddress import IPv4Network
import os

from acp_executor.evidence import atomic_json, read_json


@contextmanager
def locked_leases(deployment):
    # All worker helpers share this Linux deployment directory. The directory
    # inode stays in place when the lease ledger is atomically replaced.
    import fcntl
    fd = os.open(deployment, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        path = deployment / "network-leases.json"
        yield path, read_json(path) if path.exists() else {}
    finally:
        os.close(fd)


def reserve(root, owner):
    deployment = root.parent.parent
    configuration = deployment / "network-pool.json"
    if not configuration.is_file():
        return
    with locked_leases(deployment) as (ledger, leases):
        config = read_json(configuration)
        pool = IPv4Network(config["cidr"])
        if (not any(pool.subnet_of(IPv4Network(cidr)) for cidr in
                    ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))
                or not 16 <= pool.prefixlen <= 27):
            raise ValueError("expected a private IPv4 trial pool with /27 owner blocks")
        key = owner.project("supervisor")
        occupied = set()
        for lease in leases.values():
            block = IPv4Network(lease["block"])
            if block.prefixlen != 27 or not block.subnet_of(pool) or block in occupied:
                raise ValueError("active owner leases do not match the configured pool")
            occupied.add(block)
        if key in leases:
            if leases[key]["input_sha256"] != owner.input_sha256:
                raise ValueError("trial network lease owner changed")
            block = IPv4Network(leases[key]["block"])
        else:
            block = next((b for b in pool.subnets(new_prefix=27) if b not in occupied), None)
            if block is None:
                raise ValueError("deployment trial network pool exhausted")
            leases[key] = {"block": str(block), "input_sha256": owner.input_sha256}
            atomic_json(ledger, leases)
        # The worker can reconstruct this file after a crash between writes.
        agent, verifier = block.subnets(new_prefix=28)
        assigned = {"agent": str(agent), "verifier": str(verifier)}
        binding = root / "input" / "network-subnets.json"
        if binding.exists():
            if read_json(binding) != assigned:
                raise ValueError("immutable trial network assignment changed")
        else:
            atomic_json(binding, assigned)
            binding.chmod(0o444)


def release(root, owner):
    deployment = root.parent.parent
    if not (deployment / "network-leases.json").is_file():
        return
    with locked_leases(deployment) as (ledger, leases):
        key = owner.project("supervisor")
        if key in leases:
            if leases[key]["input_sha256"] != owner.input_sha256:
                raise ValueError("refusing to release a different owner's subnet")
            del leases[key]
            atomic_json(ledger, leases)


def assigned_subnet(root, role):
    binding = root / "input" / "network-subnets.json"
    return read_json(binding)[role] if binding.is_file() else None
