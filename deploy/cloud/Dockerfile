# syntax=docker/dockerfile:1.7
# Multi-stage image for Mote Cloud: React UI + stateless Go control plane + mock sandbox/COS/LLM/MCP tools.
# Build context is the repository root: docker build -f deploy/cloud/Dockerfile -t mote-cloud:local .

FROM node:24-bookworm-slim AS web
WORKDIR /src/platform/cloud/web
COPY platform/cloud/web/package.json platform/cloud/web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY platform/cloud/web/ ./
RUN npm run build

FROM golang:1.27-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/platform/cloud/web/dist ./platform/cloud/web/dist
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -ldflags="-s -w" -o /out/mote ./cmd/mote \
 && go build -trimpath -ldflags="-s -w" -o /out/mote-cloud ./cmd/mote-cloud \
 && go build -trimpath -ldflags="-s -w" -o /out/mote-cloud-sandboxd ./cmd/mote-cloud-sandboxd \
 && go build -trimpath -ldflags="-s -w" -o /out/mote-cloud-mock-llm ./cmd/mote-cloud-mock-llm \
 && go build -trimpath -ldflags="-s -w" -o /out/mote-cloud-mock-mcp ./cmd/mote-cloud-mock-mcp \
 && go build -trimpath -ldflags="-s -w" -o /out/mote-cloud-mock-cos ./cmd/mote-cloud-mock-cos

FROM debian:bookworm-slim AS runtime
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates python3 curl \
 && rm -rf /var/lib/apt/lists/*
COPY --from=builder /out/ /usr/local/bin/
ENV PATH="/usr/local/bin:${PATH}" \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8
WORKDIR /home/mote
EXPOSE 8080 8095 9000 4010 8090
CMD ["/usr/local/bin/mote-cloud"]
