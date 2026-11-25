import hashlib
import json
import re
from pathlib import Path

from jsonschema import validate

PAGE_SIZE = 24
PAGE_BYTES = 16000
FACT = re.compile(r"\{\{(f_[a-f0-9]{24})\}\}")


class Evidence:
    def __init__(self, path: Path, digest: str, rubric: dict, prose_rules=None):
        with path.open("rb") as stream:
            if hashlib.file_digest(stream, "sha256").hexdigest() != digest:
                raise ValueError("evidence_digest_mismatch")
        self.path = path
        self.digest = digest
        self.rubric = rubric
        rules = prose_rules or {}
        self.quantity = re.compile(rules["uncited_quantity"]) if rules else None
        self.private = [
            re.compile(pattern, re.ASCII) for pattern in rules.get("private_text", [])
        ]
        self.seen = {}
        self.draft = None
        self.steps = []

    def page(self, category, cursor=0, attempt_id="", kind="", query=""):
        rows = []
        size = 0
        matched = 0
        with self.path.open(encoding="utf-8") as data:
            for line in data:
                fact = json.loads(line)
                group = fact["kind"]
                if category == "evidence":
                    if (
                        group in {"comparison", "case"}
                        or fact.get("attempt_id") != attempt_id
                    ):
                        continue
                elif group != category:
                    continue
                if kind and kind != group:
                    continue
                if (
                    query
                    and query.casefold()
                    not in (fact["label"] + " " + fact["value"]).casefold()
                ):
                    continue
                if matched < cursor:
                    matched += 1
                    continue
                if rows and (
                    len(rows) >= PAGE_SIZE or size + len(line.encode()) > PAGE_BYTES
                ):
                    return {"facts": rows, "next_cursor": matched}
                self.seen[fact["id"]] = fact.get("attempt_id", "")
                rows.append(fact)
                size += len(line.encode())
                matched += 1
        return {"facts": rows, "next_cursor": None}

    def submit(self, findings, cases):
        if self.draft is not None:
            raise ValueError("report_already_submitted")
        issues = []
        for index, item in enumerate([*findings, *cases]):
            refs = set(item["citations"])
            if not refs or not refs.issubset(self.seen):
                raise ValueError("cite_only_facts_returned_by_tools")
            texts = {
                "text": item.get("text", ""),
                "next_check": item.get("next_check", ""),
            }
            if "checks" in item:
                if not item["attempt_id"] or any(
                    self.seen[k] != item["attempt_id"] for k in refs
                ):
                    raise ValueError("trial_citation_scope_mismatch")
                validate(
                    {"summary": item["summary"], "checks": item["checks"]},
                    self.rubric["schema"],
                )
                texts = {"summary": item["summary"]}
                texts.update(
                    {
                        f"checks.{name}.explanation": c["explanation"]
                        for name, c in item["checks"].items()
                    }
                )
            group = (
                f"findings[{index}]"
                if index < len(findings)
                else f"case_analyses[{index - len(findings)}]"
            )
            for field, text in texts.items():
                stripped = FACT.sub("", text)
                if (
                    not text.strip()
                    or re.search(r"[\d{}]", stripped)
                    or not set(FACT.findall(text)) <= refs
                ):
                    issues.append(f"{group}.{field}: use cited fact placeholders")
                if self.quantity and self.quantity.search(stripped):
                    issues.append(f"{group}.{field}: remove uncited quantity wording")
                if any(pattern.search(stripped) for pattern in self.private):
                    issues.append(
                        f"{group}.{field}: remove private text and use words for slash separators"
                    )
        if issues:
            raise ValueError(
                "use_cited_fact_placeholders_for_numbers; " + "; ".join(issues)
            )
        self.draft = {
            "bundle_sha256": self.digest,
            "findings": findings,
            "case_analyses": cases,
        }
        return {"submitted": True}
