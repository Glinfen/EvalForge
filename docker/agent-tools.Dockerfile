# Built from a separately verified runner image containing the locked PatchLoop source.
ARG RUNNER_IMAGE
FROM ${RUNNER_IMAGE} AS cli-tools
USER root
COPY runner /opt/acp/runner
ARG PATCHLOOP_ROOT
COPY ${PATCHLOOP_ROOT}/source /opt/acp/build/patchloop-source
COPY ${PATCHLOOP_ROOT}/runner-source.lock.json /opt/acp/build/runner-source.lock.json
RUN uv sync --project /opt/acp/runner --frozen --no-dev --no-editable --reinstall-package patchloop && python /opt/acp/scripts/verify_patchloop_source.py
ARG CODEX_VERSION=0.169.0
COPY build/agent-tools/codex-${CODEX_VERSION}/runtime /opt/acp/codex/
RUN cd /opt/acp/codex && sha256sum -c SHA256SUMS && chmod 755 bin/* codex-path/rg codex-resources/bwrap && bin/codex --version | grep -Fx "codex-cli ${CODEX_VERSION}"
COPY executor/acp_executor/task_runtime.py /opt/acp/task_runtime.py
RUN mkdir -p /installed-agent /logs/agent /logs/artifacts /logs/verifier && chown -R 10001:10001 /installed-agent /logs
LABEL acp.patchloop_source="9b0db124ab795541db358fa4427d2fee52f5dd0627afa26c3fdf41470d81fe75" acp.codex_version="${CODEX_VERSION}"
ENV PATH=/opt/acp/codex/bin:/opt/acp/codex/codex-path:/opt/acp/venv/bin:$PATH
USER 10001:10001
ENTRYPOINT []
CMD ["sleep", "infinity"]

FROM cli-tools AS evaluation-tools
USER root
COPY build/agent-tools/patchloop-eval/patchloop-runtime.tar /opt/acp/patchloop-eval/
COPY build/agent-tools/patchloop-eval/harbor_protocol.py build/agent-tools/patchloop-eval/harbor_worker.py build/agent-tools/patchloop-eval/run_swebench.py build/agent-tools/patchloop-eval/landlockpy-0.2.1-py3-none-any.whl /opt/acp/patchloop-eval/
COPY executor/patchloop-eval.lock.json /opt/acp/patchloop-eval/lock.json
RUN /opt/acp/venv/bin/python -m venv --without-pip /opt/acp/venv/patchloop-main && \
    /opt/acp/venv/bin/python -c "import hashlib,json,pathlib,tarfile; p=pathlib.Path('/opt/acp/patchloop-eval'); a=p/'patchloop-runtime.tar'; assert hashlib.sha256(a.read_bytes()).hexdigest()==json.loads((p/'lock.json').read_bytes())['runtime_sha256']; tarfile.open(a).extractall('/opt/acp/venv/patchloop-main/runtime', filter='data')" && \
    /opt/acp/venv/patchloop-main/bin/python -c "import pathlib,sysconfig; p=pathlib.Path(sysconfig.get_path('purelib')); (p/'acp-patchloop.pth').write_text('/opt/acp/venv/patchloop-main/runtime/src\n/opt/acp/venv/lib/python3.12/site-packages\n')"
COPY executor/acp_executor/patchloop_eval.py executor/acp_executor/patchloop_tool.py /opt/acp/
COPY runner/acp_runner/process.py /opt/acp/venv/lib/python3.12/site-packages/acp_runner/process.py
RUN /opt/acp/venv/bin/python -c "import ctypes; ctypes.CDLL('libseccomp.so.2')"
USER 10001:10001
