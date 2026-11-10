ARG AGENT_TOOLS_IMAGE
FROM ${AGENT_TOOLS_IMAGE}
USER root
COPY fixture /opt/acp/fixtures/pagination-one-based
RUN cp -a /opt/acp/fixtures/pagination-one-based /workspace/repo && chown -R 10001:10001 /workspace && chmod -R a-w /opt/acp/fixtures
USER 10001:10001
WORKDIR /workspace/repo
RUN git -c core.autocrlf=false init -q && git add . && git -c user.name=ACP -c user.email=acp@localhost -c commit.gpgsign=false commit -qm baseline
