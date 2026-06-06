# Multi-stage build for the agentloop binary. The runtime stage installs
# the acpx CLI pinned in pnpm-lock.yaml; the agent CLI itself (Claude,
# Codex, Gemini, …) is launched by acpx and is not baked into this image.
# See KUBERNETES.md for the Kubernetes deployment that consumes the image.

# Build stage
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/agentloop .

# Runtime stage
FROM node:22-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
        git ca-certificates tini && rm -rf /var/lib/apt/lists/*
WORKDIR /agentloop
COPY package.json pnpm-lock.yaml ./
RUN corepack enable && pnpm install --frozen-lockfile
COPY --from=build /out/agentloop /usr/local/bin/agentloop
ENV PATH=/agentloop/node_modules/.bin:$PATH
ENTRYPOINT ["/usr/bin/tini", "--"]
