from harbor.agents.nop import NopAgent

from acp_executor.evidence import barrier, event


class FixtureAgent(NopAgent):
    @staticmethod
    def name() -> str:
        return "acp-lifecycle-fixture"

    async def run(self, instruction, environment, context) -> None:
        event(environment.acp_shared, "agent", "agent_started")
        await barrier(environment.acp_shared, "agent.running", environment.acp_barrier)
        result = await environment.exec(
            "test ! -S /var/run/docker.sock && test $(id -u) = 10001 "
            "&& test $(id -g) = 10001 && mkdir -p /tmp/workspace "
            "&& printf 'lifecycle-ok\\n' > /tmp/workspace/answer.txt",
            timeout_sec=15,
        )
        if result.return_code != 0:
            raise RuntimeError("fixture failed to write artifact with expected UID/GID")
        event(environment.acp_shared, "agent", "agent_completed")
