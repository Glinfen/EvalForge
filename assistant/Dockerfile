FROM python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c
RUN pip install --no-cache-dir uv==0.12.5
WORKDIR /opt/assistant
COPY assistant/pyproject.toml assistant/uv.lock ./
RUN uv sync --frozen --no-dev --no-install-project
COPY assistant/acp_assistant acp_assistant
ENV HOME=/tmp OH_PERSISTENCE_DIR=/tmp/sdk-state OPENHANDS_SUPPRESS_BANNER=1 DO_NOT_TRACK=1 LITELLM_LOCAL_MODEL_COST_MAP=True OTEL_SDK_DISABLED=true PYTHONDONTWRITEBYTECODE=1
USER 10001:10001
ENTRYPOINT ["/opt/assistant/.venv/bin/python","-m","acp_assistant.runtime"]
