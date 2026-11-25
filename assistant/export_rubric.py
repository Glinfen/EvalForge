"""Regenerate the checked-in analysis contract with the executor's pinned Harbor."""

import importlib.metadata
import json
from pathlib import Path
from harbor.analyze.analyzer import DEFAULT_RUBRIC_PATH
from harbor.analyze.models import (
    build_analyze_response_model,
    build_criteria_guidance,
    load_rubric,
)

if __name__ == "__main__":
    rubric = load_rubric(DEFAULT_RUBRIC_PATH)
    result = {
        "harbor": importlib.metadata.version("harbor"),
        "guidance": build_criteria_guidance(rubric),
        "schema": build_analyze_response_model(rubric).model_json_schema(),
    }
    dest = Path(__file__).parent / "acp_assistant/harbor-rubric.json"
    dest.write_text(
        json.dumps(result, ensure_ascii=False, indent=2) + "\n",
        encoding="utf-8",
        newline="\n",
    )
