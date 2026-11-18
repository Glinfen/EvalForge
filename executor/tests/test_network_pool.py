import json
import os
from concurrent.futures import ThreadPoolExecutor
from ipaddress import IPv4Network

import pytest

from acp_executor.identity import Owner
from acp_executor.network_pool import assigned_subnet, release, reserve


@pytest.mark.skipif(os.name != "posix", reason="the execution worker uses Linux file locks")
def test_concurrent_owners_recovery_exhaustion_and_release(tmp_path):
    deployment = tmp_path / "shared"
    deployment.mkdir()
    (deployment / "network-pool.json").write_text('{"cidr":"10.237.144.0/22"}')
    def attempt(index):
        owner = Owner("shared", "attempt", f"{index:032x}", "a" * 64)
        root = deployment / "attempt" / owner.owner_id
        (root / "input").mkdir(parents=True)
        return root, owner

    owners = [attempt(i) for i in range(33)]
    with ThreadPoolExecutor(max_workers=30) as threads:
        list(threads.map(lambda pair: reserve(*pair), owners[:32]))
    subnets = [assigned_subnet(root, role) for root, _ in owners[:32] for role in ("agent", "verifier")]
    assert len(set(subnets)) == 64
    assert all(IPv4Network(s).subnet_of(IPv4Network("10.237.144.0/22")) for s in subnets)
    root, owner = owners[0]
    # A crash after ledger publication can leave the frozen input unwritten.
    (root / "input/network-subnets.json").unlink()
    reserve(root, owner)
    assert assigned_subnet(root, "agent") == subnets[0]
    with pytest.raises(ValueError, match="exhausted"):
        reserve(*owners[-1])
    release(root, owner)
    release(root, owner)
    reserve(*owners[-1])
    assert assigned_subnet(owners[-1][0], "agent") == subnets[0]
    assert len(json.loads((deployment / "network-leases.json").read_bytes())) == 32
