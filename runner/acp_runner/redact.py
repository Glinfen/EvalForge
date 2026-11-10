"""Shared dependency-free redaction for legacy artifacts and v2 collection."""
import re


class Redactor:
    def __init__(self, secrets: list[str] | None = None):
        self.secrets = sorted((s for s in (secrets or []) if s), key=len, reverse=True)

    def text(self, value: str) -> str:
        for secret in self.secrets:
            value = value.replace(secret, "[REDACTED]")
        value = re.sub(r"(?i)(bearer\s+)\S+", r"\1[REDACTED]", value)
        value = re.sub(r"(?i)((?:api[_-]?key|token|password|secret)\s*[=:]\s*)[^\s,;]+", r"\1[REDACTED]", value)
        value = re.sub(r"(postgres(?:ql)?://[^:/\s]+:)[^@\s]+@", r"\1[REDACTED]@", value)
        return value

    def value(self, value):
        if isinstance(value, dict):
            return {key: ("[REDACTED]" if re.search(r"(?i)(api[_-]?key|password|secret|authorization|^token$)", key)
                          else self.value(item)) for key, item in value.items()}
        if isinstance(value, list):
            return [self.value(item) for item in value]
        return self.text(value) if isinstance(value, str) else value
