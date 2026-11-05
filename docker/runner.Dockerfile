FROM python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
RUN pip install --no-cache-dir uv==0.12.5
WORKDIR /opt/acp
COPY build/patchloop-source build/patchloop-source
COPY build/runner-source.lock.json build/runner-source.lock.json
COPY scripts/verify_patchloop_source.py scripts/verify_patchloop_source.py
RUN python scripts/verify_patchloop_source.py
COPY datasets datasets
COPY runner runner
COPY testdata testdata
ENV UV_PROJECT_ENVIRONMENT=/opt/acp/venv UV_PYTHON_DOWNLOADS=never
RUN uv sync --project runner --frozen --no-dev --no-editable && chmod -R a-w build/patchloop-source && mkdir /workspace /output && chown 10001:10001 /workspace /output && printf 'acp-runner-v1\n' > /etc/acp-runner-container
ENV PATH=/opt/acp/venv/bin:$PATH PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 ACP_FIXTURE_ROOT=/opt/acp/build/patchloop-source ACP_WORKSPACE=/workspace HOME=/tmp/acp-home
USER 10001:10001
ENTRYPOINT ["python", "-m", "acp_runner"]
