FROM golang:1.26.6-bookworm@sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36 AS build
WORKDIR /src
ENV GOTOOLCHAIN=local CGO_ENABLED=0
ARG GOPROXY=https://proxy.golang.org,direct
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
COPY migrations migrations
COPY datasets datasets
RUN go build -trimpath -o /out/worker ./cmd/worker

FROM docker:29.1.3-cli@sha256:4fa0ee1f3a7e4354c4ea34558b6d4ee32859baf4973d4c8ccc8e7fe3dd730c04 AS cli
FROM python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c
COPY --from=cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=cli /usr/local/libexec/docker/cli-plugins/docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
COPY --from=build /out/worker /usr/local/bin/worker
# The worker-side bridge has only stdlib dependencies. Harbor and providers
# stay in the pinned executor image; controller data is never mounted there.
COPY executor/acp_executor/__init__.py executor/acp_executor/control.py executor/acp_executor/resources.py executor/acp_executor/evidence.py executor/acp_executor/identity.py executor/acp_executor/native.py executor/acp_executor/network_pool.py executor/acp_executor/task_runtime.py executor/acp_executor/native_tool_container.py executor/acp_executor/native_command.py /opt/acp/acp_executor/
ENV ACP_EXECUTOR_MODULE_ROOT=/opt/acp PYTHONDONTWRITEBYTECODE=1
RUN install -d -o 10001 -g 10001 -m 0700 /var/lib/acp-meter
USER 10001:10001
ENTRYPOINT ["worker"]
