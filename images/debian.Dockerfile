FROM debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update && apt-get install -y --no-install-recommends \
    bash \
    coreutils \
    curl \
    wget \
    git \
    jq \
    python3 \
    python3-pip \
    python3-venv \
    nodejs \
    npm \
    vim-tiny \
    less \
    unzip \
    tar \
    procps \
    file \
    ca-certificates \
    openssh-client \
    && rm -rf /var/lib/apt/lists/*

RUN useradd -m -u 1000 sandbox || true

WORKDIR /workspace
CMD ["sleep", "infinity"]
