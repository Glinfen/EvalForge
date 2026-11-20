ARG AGENT_TOOLS
ARG TASK_IMAGE
FROM ${AGENT_TOOLS} AS tools
USER root
# Collect runtime SONAMEs from the pinned toolchain, including Python's
# dynamically loaded sqlite module and PatchLoop's seccomp dependency.
RUN set -eu; mkdir /tmp/acp-agent-libs; \
    for lib in libsqlite3.so.0 libseccomp.so.2 libffi.so.8 libbz2.so.1.0 liblzma.so.5 libssl.so.3 libcrypto.so.3 libexpat.so.1 libz.so.1; do \
        path="$(ldconfig -p | awk -v name="$lib" '$1 == name {print $NF; exit}')"; \
        test -n "$path"; cp -L "$path" "/tmp/acp-agent-libs/$lib"; \
    done
FROM ${TASK_IMAGE}
USER root
ARG WORKSPACE
ARG SOURCE_SHA
ARG NATIVE_USER
ARG NATIVE_AGENT_USER
ARG NATIVE_RUNTIME
ARG CODEX_VERSION
ARG PATCHLOOP_SOURCE
COPY --from=tools /opt/acp /opt/acp
COPY patchloop_eval.py task_runtime.py patchloop_tool.py native_command.py native_paths.py /opt/acp/
COPY patchloop-eval.lock.json /opt/acp/patchloop-eval/lock.json
COPY process.py /opt/acp/venv/lib/python3.12/site-packages/acp_runner/process.py
COPY --from=tools /usr/local/bin/python3.12 /opt/acp/python/bin/python3.12
COPY --from=tools /usr/local/lib/libpython3.12.so* /opt/acp/python/lib/
COPY --from=tools /usr/local/lib/python3.12 /opt/acp/python/lib/python3.12
COPY --from=tools /tmp/acp-agent-libs /opt/acp/agent-libs
RUN set -eu; mkdir -p /opt/acp/missing-libs; \
    for lib in /opt/acp/agent-libs/*; do \
        name="${lib##*/}"; \
        if ! ldconfig -p | awk -v name="$name" '$1 == name {seen=1} END {exit !seen}'; then \
            ln -s "$lib" "/opt/acp/missing-libs/$name"; \
        fi; \
    done; \
    printf '%s\n' /opt/acp/missing-libs > /etc/ld.so.conf.d/zz-acp-agent.conf; ldconfig
RUN set -eu; test "$(realpath "$WORKSPACE")" = "$WORKSPACE"; test -d "$WORKSPACE"; \
    for v in /opt/acp/venv /opt/acp/venv/patchloop-main; do \
        if test -f "$v/pyvenv.cfg"; then ln -sf /opt/acp/python/bin/python3.12 "$v/bin/python"; \
            sed -i 's|^home = .*|home = /opt/acp/python/bin|' "$v/pyvenv.cfg"; fi; done; \
    mkdir -p /logs /installed-agent /tmp/acp-home /tests; \
    test ! -L /tests; \
    if test -d "$WORKSPACE/.git"; then git config --system --add safe.directory "$WORKSPACE"; fi; \
    chgrp -R 10001 "$WORKSPACE"; chmod -R g+rwX "$WORKSPACE"; \
    chown -R 10001:10001 /logs /installed-agent /tmp/acp-home
RUN /opt/acp/venv/bin/python -I -S /opt/acp/native_paths.py seed-gradle && \
    chown -R "$NATIVE_AGENT_USER" /tmp/acp-home /installed-agent
LABEL acp.native_source="${SOURCE_SHA}" acp.native_runtime="${NATIVE_RUNTIME}" acp.native_user="${NATIVE_USER}" acp.patchloop_source="${PATCHLOOP_SOURCE}" acp.codex_version="${CODEX_VERSION}"
WORKDIR ${WORKSPACE}
USER 10001:10001
RUN test -w . && /opt/acp/venv/bin/python -c 'import patchloop' && \
    /opt/acp/venv/patchloop-main/bin/python -I -c 'import sys, ctypes, patchloop; sys.path.insert(0, "/opt/acp"); import patchloop_eval, task_runtime; ctypes.CDLL("libseccomp.so.2"); patchloop_eval.verify_runtime(patchloop, task_runtime.MAIN_EVAL_ADAPTER); patchloop_eval.verify_bundle()' && \
    /opt/acp/codex/bin/codex --version | grep -Fx "codex-cli ${CODEX_VERSION}"
ENTRYPOINT []
CMD ["sleep", "infinity"]
