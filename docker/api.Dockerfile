ARG NODE_IMAGE=node:24.11.0-bookworm-slim@sha256:76d0ed0ed93bed4f4376211e9d8fddac4d8b3fbdb54cc45955696001a3c91152
FROM ${NODE_IMAGE} AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/index.html web/tsconfig.json web/vite.config.ts ./
COPY web/src src
RUN npm run build

FROM golang:1.26.6-bookworm@sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36 AS build
WORKDIR /src
ENV GOTOOLCHAIN=local CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
COPY migrations migrations
COPY datasets datasets
RUN go build -trimpath -o /out/api ./cmd/api && go build -trimpath -o /out/migrate ./cmd/migrate && go build -trimpath -o /out/seed ./cmd/seed && go build -trimpath -o /out/healthcheck ./cmd/healthcheck
RUN go build -trimpath -o /out/meter ./cmd/meter && go build -trimpath -o /out/reconcile-usage ./cmd/reconcile-usage
RUN mkdir -p /var/lib/acp-meter /var/lib/acp-assistant-meter

FROM scratch
COPY --from=build --chown=10001:10001 /var/lib/acp-meter /var/lib/acp-meter
COPY --from=build --chown=10001:10001 /var/lib/acp-assistant-meter /var/lib/acp-assistant-meter
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/ /usr/local/bin/
COPY --from=web /web/dist /opt/acp/web
ENV ACP_WEB_ROOT=/opt/acp/web
USER 10001:10001
ENTRYPOINT ["api"]
