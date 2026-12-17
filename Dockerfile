FROM golang:1.26.12-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ai-terminal ./cmd/server

FROM alpine:3.23

RUN apk add --no-cache \
    ca-certificates \
    tzdata \
    bash \
    coreutils \
    curl \
    wget \
    git \
    jq \
    python3 \
    py3-pip \
    nodejs \
    npm \
    vim \
    less \
    unzip \
    tar \
    procps \
    file \
    openssh-client \
    su-exec \
    tini \
    && adduser -D -u 1000 -h /home/sandbox sandbox

WORKDIR /app
COPY --from=build /out/ai-terminal /app/ai-terminal
COPY deploy/entrypoint.sh /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh \
    && mkdir -p /data/workspace /data/runtime /home/sandbox \
    && chown -R sandbox:sandbox /data /home/sandbox

ENV AT_DATA_DIR=/data \
    AT_LISTEN_ADDR=:8080 \
    AT_SANDBOX_RUNTIME=local \
    AT_SANDBOX_NETWORK=bridge \
    AT_SANDBOX_WORKSPACE=/data/workspace \
    AT_RUNTIME_DIR=/data/runtime \
    AT_LOCAL_CONTAINER=1
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD-SHELL addr="${AT_LISTEN_ADDR:-:8080}"; port="${addr##*:}"; wget -qO- "http://127.0.0.1:$port/healthz" >/dev/null || exit 1
ENTRYPOINT ["/app/entrypoint.sh"]
