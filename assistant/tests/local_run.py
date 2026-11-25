"""Run the production SDK against a local browser acceptance fixture."""

import os
import sys
from pathlib import Path

from acp_assistant.runtime import execute


def main():
    root = Path(sys.argv[1])
    execute(
        root / "input",
        root / "output",
        sys.argv[2],
        os.environ.pop("ACP_OPERATION_TOKEN"),
    )


if __name__ == "__main__":
    main()
