# syntax=docker/dockerfile:1
FROM node:22.20.0-bookworm-slim AS dashboard
ARG APP_VERSION
WORKDIR /src/dashboard
RUN corepack enable && corepack prepare pnpm@9.15.9 --activate
COPY dashboard/package.json dashboard/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile --ignore-scripts
COPY dashboard ./
RUN test -n "$APP_VERSION" && pnpm exec vite build --configLoader runner && node scripts/prepare-dashboard.mjs world-mcp "$APP_VERSION"

FROM scratch AS dashboard-artifact
COPY --from=dashboard /src/dashboard/dist/ /

FROM golang:1.26.5-bookworm AS build
ARG APP_VERSION
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal ./internal
COPY migrations ./migrations
COPY services/world-mcp-server ./services/world-mcp-server
RUN test -n "$APP_VERSION" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -X github.com/verdantflarehub/verdantflare-app-world/internal/buildinfo.Version=$APP_VERSION" -o /out/world-mcp-server ./services/world-mcp-server

FROM gcr.io/distroless/static-debian12:nonroot
ARG APP_VERSION
LABEL org.opencontainers.image.version=$APP_VERSION
COPY --from=build /out/world-mcp-server /app/world-mcp-server
COPY --from=dashboard /src/dashboard/dist /app/dashboard
ENV WORLD_MCP_LISTEN=0.0.0.0:8444
ENV WORLD_MCP_HTTP_LISTEN=0.0.0.0:8443
ENV WORLD_MCP_DASHBOARD_DIR=/app/dashboard
EXPOSE 8443 8444
USER 65532:65532
ENTRYPOINT ["/app/world-mcp-server"]
CMD ["serve"]
