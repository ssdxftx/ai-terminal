FROM alpine:3.20

RUN apk add --no-cache \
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
    ca-certificates \
    openssh-client

RUN adduser -D -u 1000 sandbox || true

WORKDIR /workspace
CMD ["sleep", "infinity"]
