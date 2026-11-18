from dataclasses import asdict, dataclass
import re


@dataclass(frozen=True)
class Owner:
    deployment_id: str
    owner_kind: str
    owner_id: str
    input_sha256: str

    def __post_init__(self):
        if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,47}", self.deployment_id):
            raise ValueError("invalid deployment identity")
        if self.owner_kind not in {"attempt", "grade"}:
            raise ValueError("invalid owner kind")
        if not re.fullmatch(r"[a-f0-9]{32}", self.owner_id):
            raise ValueError("invalid owner id")
        if not re.fullmatch(r"[a-f0-9]{64}", self.input_sha256):
            raise ValueError("invalid input hash")

    def as_dict(self):
        return asdict(self)

    def project(self, role: str) -> str:
        if role not in {"agent", "verifier", "supervisor", "tools"}:
            raise ValueError("unsupported resource role")
        return f"acp-{self.deployment_id}-{self.owner_kind}-{self.owner_id}-{role}"

    def labels(self, role: str) -> dict[str, str]:
        return {**{f"acp.{k}": v for k, v in self.as_dict().items()},
                "acp.role": role, "acp.project": self.project(role)}


def fixed_image(image: str) -> str:
    if not re.fullmatch(r"(?:[a-zA-Z0-9_./:-]+@)?sha256:[a-f0-9]{64}", image):
        raise ValueError("an immutable image digest or local image ID is required")
    return image
