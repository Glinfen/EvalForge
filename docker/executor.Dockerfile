FROM docker:29.1.3-cli@sha256:4fa0ee1f3a7e4354c4ea34558b6d4ee32859baf4973d4c8ccc8e7fe3dd730c04 AS cli
FROM golang:1.26.6-bookworm@sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36 AS gotools
FROM python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c AS executor
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=cli /usr/local/libexec/docker/cli-plugins/docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
RUN pip install --no-cache-dir uv==0.12.5
WORKDIR /opt/acp
COPY executor/pyproject.toml executor/uv.lock executor/
ENV PYTHONPATH=/opt/acp/shared
ENV UV_PROJECT_ENVIRONMENT=/opt/acp/venv UV_PYTHON_DOWNLOADS=never
RUN --mount=type=cache,id=acp-executor-uv,target=/root/.cache/uv uv sync --project executor --frozen --no-dev --no-install-project
COPY executor/acp_executor executor/acp_executor
COPY scripts/prepare_harbor_tasks.py scripts/import_harbor_dataset.py scripts/native_task_images.py /opt/acp/scripts/
COPY docker/native-task.Dockerfile /opt/acp/docker/
COPY executor/patchloop-eval.lock.json /opt/acp/executor/
COPY runner/acp_runner/process.py /opt/acp/runner/acp_runner/
COPY runner/acp_runner/__init__.py runner/acp_runner/redact.py /opt/acp/shared/acp_runner/
# Source archives have stable timestamps. Build the project wheel from these
# bytes on every source change, independently of uv's local-project cache.
RUN --mount=type=cache,id=acp-executor-uv,target=/root/.cache/uv \
    uv build executor --wheel --out-dir /tmp/acp-wheel && \
    uv pip install --python /opt/acp/venv/bin/python --no-cache --no-deps /tmp/acp-wheel/*.whl
ENV PATH=/opt/acp/venv/bin:$PATH PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 HOME=/tmp/acp-home LITELLM_LOCAL_MODEL_COST_MAP=True
ARG AGENT_BINDINGS=executor/deepseek-evaluation.toml
COPY ${AGENT_BINDINGS} /opt/acp/provider-binding.source
RUN python -c "import json; from pathlib import Path; from acp_executor.catalog import load_provider_bindings; Path('/opt/acp/agent-bindings.json').write_text(json.dumps(load_provider_bindings(Path('/opt/acp/provider-binding.source')), sort_keys=True), encoding='utf-8')"
USER 10001:10001
ENTRYPOINT ["python", "-m", "acp_executor.supervisor"]

# An explicit test target, never used as the supervisor image.
FROM executor AS verification
USER root
RUN --mount=type=cache,id=acp-executor-uv,target=/root/.cache/uv uv sync --project executor --frozen --no-install-project --inexact
COPY --from=gotools /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:/opt/acp/venv/bin:$PATH GOTOOLCHAIN=local

FROM executor AS runtime
