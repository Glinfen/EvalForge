"""Run the HTTP-only offline acceptance flow; never enables real execution."""
import argparse
import json
import uuid
from demo import APIError, Client, run_flow

if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mode", choices=("fake",), default="fake")
    parser.add_argument("--output-dir", default="build/smoke-" + uuid.uuid4().hex[:8])
    args = parser.parse_args()
    try:
        print(json.dumps(run_flow(Client(), args.output_dir), indent=2))
    except (APIError, OSError, AssertionError) as error:
        raise SystemExit(str(error) if isinstance(error, APIError) else "smoke validation/output failed; inspect sanitized service logs")
