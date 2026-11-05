"""Remove only the database/network explicitly owned by this verification run."""
import argparse
import json
import subprocess
from pathlib import Path

if not str(Path(__file__).resolve()).startswith("/data/agent-control-plane/"):
    raise SystemExit("run only in the dedicated server directory")
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--stage", choices=("task0103", "task0405", "task06", "task07"), default="task0103")
stage = parser.parse_args().stage
resources = (("container", f"acp-{stage}-db"), ("network", f"acp-{stage}"))
# Check both ownership labels before deleting either resource.
for kind, name in resources:
    process = subprocess.run(["docker", kind, "inspect", name], capture_output=True, text=True)
    if process.returncode:
        raise SystemExit(f"cannot inspect {name}; no cleanup attempted for this resource")
    info = json.loads(process.stdout)[0]
    labels = info["Config"]["Labels"] if kind == "container" else info["Labels"]
    if labels.get("acp.verification") != stage:
        raise SystemExit(f"ownership mismatch: {name}")
for kind, name in resources:
    if kind == "container":
        subprocess.run(["docker", "rm", "-f", "-v", name], check=True)
    else:
        subprocess.run(["docker", "network", "rm", name], check=True)
