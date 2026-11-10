"""Fixed-patch agent used only by the explicit no-model Docker gate."""
import base64
import json
import shlex

from harbor.agents.base import BaseAgent


class FixedPatch(BaseAgent):
    def __init__(self, *, patch, correct, **kwargs):
        super().__init__(**kwargs)
        self.patch, self.correct = patch, correct

    @staticmethod
    def name():
        return "fixed-patch-verification"

    def version(self):
        return "1"

    async def setup(self, environment):
        pass

    async def run(self, instruction, environment, context):
        payload = base64.b64encode(json.dumps({"patch": self.patch, "correct": self.correct}).encode()).decode()
        script = r"""import base64,json
from pathlib import Path
v=json.loads(base64.b64decode(__PAYLOAD__))
p=Path('/workspace/repo')/v['patch']['file']
s=p.read_text()
if v['correct']:
 for old,new in v['patch']['replacements']:
  assert old in s
  s=s.replace(old,new)
else:
 s+='\n# Negative control retains original defect.\n'
p.write_text(s)
""".replace("__PAYLOAD__", repr(payload))
        result = await environment.exec(shlex.join(["/opt/acp/venv/bin/python", "-c", script]), timeout_sec=20)
        if result.return_code:
            raise ValueError("fixed patch failed: " + (result.stdout or result.stderr or "")[-2000:])
