ARG AGENT_TOOLS_IMAGE
FROM ${AGENT_TOOLS_IMAGE} AS tools
FROM swerebenchv2/open-jarvis__openjarvis-465@sha256:3e8fd01c862645859e7223feccb1d3847f6a3f1a0679f1b685822a36a4783b2d
USER root
COPY --from=tools /usr/local/lib/libpython3.12.so* /usr/local/lib/
COPY --from=tools /usr/local/lib/python3.12 /usr/local/lib/python3.12
COPY --from=tools /usr/local/bin/python3.12 /usr/local/bin/python3.12
COPY --from=tools /opt/acp /opt/acp
RUN ldconfig && ln -sf /usr/local/bin/python3.12 /opt/acp/venv/bin/python && mkdir -p /workspace /opt/acp/real-baseline /logs /installed-agent && git -C /OpenJarvis rev-parse HEAD | grep -Fx 5270149ea59f5c9eb4be23e4ab3e037a7cab8b31 && git -C /OpenJarvis archive 5270149ea59f5c9eb4be23e4ab3e037a7cab8b31 | tar -x -C /opt/acp/real-baseline && git clone --no-hardlinks -q /OpenJarvis /workspace/repo && git -C /workspace/repo checkout -q 5270149ea59f5c9eb4be23e4ab3e037a7cab8b31 && chown -R 10001:10001 /workspace /logs /installed-agent && chmod -R a-w /opt/acp/real-baseline && chmod -R a+rX /OpenJarvis
# Harbor uploads immutable tests as root. The upstream harness generates this
# one helper at a fixed path; precreate only that output for the verifier UID.
RUN mkdir -p /tests && touch /tests/parser.py && chown 10001:10001 /tests/parser.py && chmod 600 /tests/parser.py
LABEL acp.patchloop_source="9b0db124ab795541db358fa4427d2fee52f5dd0627afa26c3fdf41470d81fe75" acp.codex_version="0.157.1"
ENV PATH=/OpenJarvis/.venv/bin:/opt/acp/codex/bin:/opt/acp/codex/codex-path:/opt/acp/venv/bin:$PATH HOME=/tmp/acp-home PYTHONDONTWRITEBYTECODE=1 UV_OFFLINE=1 UV_NO_SYNC=1 UV_PROJECT_ENVIRONMENT=/OpenJarvis/.venv
USER 10001:10001
WORKDIR /workspace/repo
ENTRYPOINT []
CMD ["sleep", "infinity"]
