"""Issue the metering gateway's private TLS identity using the host's OpenSSL."""

import argparse
import ipaddress
from pathlib import Path
import re
import subprocess
import tempfile


def prepare(directory: Path, host: str):
    try:
        san = "IP:" + str(ipaddress.ip_address(host))
    except ValueError:
        if not re.fullmatch(r"[A-Za-z0-9.-]{1,253}", host):
            raise ValueError("expected the gateway IP address or DNS name")
        san = "DNS:" + host
    directory.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=directory.parent) as work:
        work = Path(work)

        def openssl(*args):
            subprocess.run(["openssl", *args], cwd=work, check=True, capture_output=True)

        openssl(
            "req",
            "-x509",
            "-newkey",
            "ec",
            "-pkeyopt",
            "ec_paramgen_curve:P-256",
            "-nodes",
            "-days",
            "730",
            "-subj",
            "/CN=ACP metering CA",
            "-addext",
            "basicConstraints=critical,CA:TRUE",
            "-addext",
            "keyUsage=critical,keyCertSign,cRLSign",
            "-keyout",
            "ca.key",
            "-out",
            "ca.pem",
        )
        openssl(
            "req",
            "-new",
            "-newkey",
            "ec",
            "-pkeyopt",
            "ec_paramgen_curve:P-256",
            "-nodes",
            "-subj",
            "/CN=ACP metering",
            "-keyout",
            "tls.key",
            "-out",
            "server.csr",
        )
        (work / "server.ext").write_text(
            f"basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nsubjectAltName={san}\n"
        )
        openssl(
            "x509",
            "-req",
            "-in",
            "server.csr",
            "-CA",
            "ca.pem",
            "-CAkey",
            "ca.key",
            "-CAcreateserial",
            "-days",
            "365",
            "-extfile",
            "server.ext",
            "-out",
            "tls.crt",
        )
        # Publish to a new directory only. A rerun cannot replace a deployed identity.
        directory.mkdir()
        for name in ("tls.key", "tls.crt", "ca.pem"):
            (work / name).chmod(0o400 if name == "tls.key" else 0o644)
            (work / name).rename(directory / name)


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("directory", type=Path)
    cli.add_argument("host", help="IP or DNS name in ACP_METER_PUBLIC_URL")
    args = cli.parse_args()
    prepare(args.directory, args.host)
