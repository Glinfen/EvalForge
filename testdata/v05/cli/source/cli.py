"""Local acceptance fixture, implementing an unattended CLI with no SDK dependency."""
import argparse
import json
import os
from pathlib import Path
from urllib.request import Request, urlopen


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--version", action="version", version="1.0.0")
    p.add_argument("--yes", action="store_true", required=True)
    p.add_argument("--input", type=Path, required=True)
    args = p.parse_args()
    body = {"model": os.environ["AGENT_MODEL"], "reasoning_effort": os.environ["AGENT_EFFORT"],
            "messages": [{"role": "user", "content": args.input.read_text("utf-8")}]}
    req = Request(os.environ["AGENT_ENDPOINT"].rstrip("/") + "/chat/completions",
                  data=json.dumps(body).encode(), headers={"Authorization": "Bearer " + os.environ["AGENT_TOKEN"],
                                                          "Content-Type": "application/json"})
    with urlopen(req, timeout=10) as response:
        answer = json.load(response)["choices"][0]["message"]["content"]
    print(answer)


if __name__ == "__main__":
    main()

