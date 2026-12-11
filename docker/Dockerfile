# syntax=docker/dockerfile:1
#
# Retask Private VM images, started as a Private VM sandbox by entrypoint.sh.
# Both are built together from this file and share the `base` stage:
#
#   slim  Ubuntu, the retask CLI, git, gh, glab and a few basics
#   full  slim plus Claude Code, Codex, Antigravity CLI, Node.js,
#         Playwright with Chromium and common dev tools (the default target)
#
#   docker buildx bake -f docker/docker-bake.hcl --load   # both, from the repo root
#
# How to run them: docker/README.md.
#
# Everything is installed outside /home/retask on purpose: that folder is the
# host folder users mount, and a mount would hide anything baked in there.

ARG BASE_IMAGE=ubuntu:latest

# === base: shared by both images ================================================
FROM ${BASE_IMAGE} AS base

# docker/VERSION: bump it whenever either tool set changes.
ARG TOOLSET_VERSION=dev

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    TZ=Etc/UTC \
    RETASK_VM_TOOLSET_VERSION=${TOOLSET_VERSION} \
    PATH=/home/retask/.local/bin:/opt/retask/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git git-lfs jq less nano openssh-client procps sudo \
      tini tzdata unzip wget xz-utils \
 && rm -rf /var/lib/apt/lists/*

# GitHub CLI from GitHub's own apt repository (Ubuntu's package lags behind).
RUN install -d -m 0755 /etc/apt/keyrings \
 && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
      -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
 && chmod a+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends gh \
 && rm -rf /var/lib/apt/lists/*

# GitLab CLI, latest release, checksum-verified.
RUN set -eux; \
    arch="$(dpkg --print-architecture)"; \
    cd /tmp; \
    release="$(curl -fsSL 'https://gitlab.com/api/v4/projects/gitlab-org%2Fcli/releases/permalink/latest')"; \
    version="$(jq -r '.tag_name | ltrimstr("v")' <<<"$release")"; \
    deb="glab_${version}_linux_${arch}.deb"; \
    curl -fsSL -o "$deb" "$(jq -r --arg n "$deb" '.assets.links[] | select(.name == $n) | .url' <<<"$release")"; \
    curl -fsSL -o glab-checksums.txt "$(jq -r '.assets.links[] | select(.name == "checksums.txt") | .url' <<<"$release")"; \
    grep " ${deb}\$" glab-checksums.txt | sha256sum -c -; \
    apt-get install -y --no-install-recommends "./$deb"; \
    rm -rf "$deb" glab-checksums.txt /var/lib/apt/lists/*

# The retask user. Non-root because `claude --dangerously-skip-permissions`
# refuses to run as root; passwordless sudo so sessions and startup.sh can
# still install things. /opt/retask belongs to retask so the tools in it can
# update themselves. safe.directory '*': Docker Desktop shows bind-mounted files
# as owned by root, and git would refuse every repository in them.
RUN (userdel --remove ubuntu 2>/dev/null || true) \
 && groupadd --gid 1000 retask \
 && useradd --uid 1000 --gid 1000 --create-home --shell /bin/bash retask \
 && echo 'retask ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/retask \
 && chmod 0440 /etc/sudoers.d/retask \
 && install -d -o retask -g retask /opt/retask /opt/retask/bin \
 && install -d /etc/retask/startup.d /usr/local/share/retask \
 && git config --system safe.directory '*' \
 && git config --system init.defaultBranch main \
 && git lfs install --system

# === retask-cli: the CLI release, downloaded once for both images ==================
FROM base AS retask-cli

# "latest" or an exact release such as 1.3.0. The container upgrades to the
# latest release on every start anyway.
ARG RETASK_VERSION=latest

RUN set -eux; \
    arch="$(dpkg --print-architecture)"; \
    if [ "$RETASK_VERSION" = latest ]; then \
      tag="$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/nwebxyz/retask-cli/releases/latest)"; \
      tag="${tag##*/}"; \
    else \
      tag="v${RETASK_VERSION#v}"; \
    fi; \
    archive="retask_${tag#v}_linux_${arch}.tar.gz"; \
    url="https://github.com/nwebxyz/retask-cli/releases/download/${tag}"; \
    cd /tmp; \
    curl -fsSL -o "$archive" "$url/$archive"; \
    curl -fsSL -o sha256sums.txt "$url/sha256sums.txt"; \
    grep " ${archive}\$" sha256sums.txt | sha256sum -c -; \
    tar -xzf "$archive" retask; \
    install -m 0755 retask /retask; \
    /retask --version

# === slim ==========================================================================
FROM base AS slim

ARG TOOLSET_VERSION=dev
LABEL org.opencontainers.image.title="retask-vm (slim)" \
      org.opencontainers.image.description="Run a Retask Private VM sandbox in Docker: the retask CLI, git, gh and glab. Bring your own agents." \
      org.opencontainers.image.source="https://github.com/nwebxyz/retask-cli" \
      org.opencontainers.image.documentation="https://docs.retask.work/guides/private-vm-docker/" \
      org.opencontainers.image.licenses="MIT" \
      work.retask.toolset.version="${TOOLSET_VERSION}"
ENV RETASK_VM_VARIANT=slim

# retask owns its binary so `retask upgrade` and connect's hourly auto-upgrade
# can replace it.
COPY --from=retask-cli --chown=retask:retask /retask /opt/retask/bin/retask
COPY --chmod=0755 entrypoint.sh /usr/local/bin/retask-entrypoint
COPY --chmod=0644 startup.sh /usr/local/share/retask/startup.sh

WORKDIR /home/retask

# The entrypoint starts as root only to match the retask user to the mounted
# folder's owner, then drops to retask. tini reaps the agents' child processes.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/retask-entrypoint"]

# === full-tools: everything full adds on top of base ===============================
# Its own stage, before the retask CLI and entrypoint, so a new CLI release or an
# entrypoint edit doesn't rebuild these layers.
FROM base AS full-tools

ARG NVM_VERSION=0.41.0
ARG NODE_VERSION=lts/*

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      bash-completion build-essential file fd-find fzf gnupg htop iproute2 \
      iputils-ping make netcat-openbsd pipx python3 python3-pip python3-venv \
      ripgrep rsync sqlite3 tmux tree vim zip zstd \
 && ln -s /usr/bin/fdfind /usr/local/bin/fd \
 && rm -rf /var/lib/apt/lists/*

# yq (mikefarah, the jq-style YAML tool; Ubuntu's yq is a different project) and uv.
RUN set -eux; \
    arch="$(dpkg --print-architecture)"; \
    curl -fsSL -o /usr/local/bin/yq "https://github.com/mikefarah/yq/releases/latest/download/yq_linux_${arch}"; \
    chmod 0755 /usr/local/bin/yq; \
    curl -fsSL https://astral.sh/uv/install.sh | env UV_INSTALL_DIR=/usr/local/bin UV_NO_MODIFY_PATH=1 sh

# /opt/nvm and /ms-playwright belong to retask so npm globals (Claude Code's
# auto-updater included) and browsers can update without sudo.
RUN install -d -o retask -g retask /opt/nvm /ms-playwright

# PLAYWRIGHT_MCP_BROWSER: playwright-cli otherwise looks for Google Chrome,
# which isn't installed (and has no Linux arm64 build).
ENV NVM_DIR=/opt/nvm \
    NODE_PATH=/opt/nvm/current/lib/node_modules \
    PLAYWRIGHT_BROWSERS_PATH=/ms-playwright \
    PLAYWRIGHT_MCP_BROWSER=chromium \
    PATH=/home/retask/.local/bin:/opt/retask/bin:/opt/nvm/current/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

USER retask

# Node.js (nvm), JavaScript tooling and the npm-based agents. /opt/nvm/current
# points at the default version, so node is on PATH without sourcing nvm;
# `nvm use` in a shell still switches versions for that shell.
RUN curl -fsSL "https://raw.githubusercontent.com/nvm-sh/nvm/v${NVM_VERSION}/install.sh" | PROFILE=/dev/null bash \
 && . "$NVM_DIR/nvm.sh" \
 && nvm install "$NODE_VERSION" \
 && nvm alias default "$NODE_VERSION" \
 && ln -s "$(dirname "$(dirname "$(nvm which default)")")" "$NVM_DIR/current" \
 && npm install -g \
      @anthropic-ai/claude-code \
      @openai/codex \
      @playwright/cli \
      playwright \
      typescript \
      tsx \
      pnpm \
      yarn \
      bun \
 && npm cache clean --force \
 && nvm cache clear

# Antigravity CLI (agy): a native binary that updates itself in place.
RUN curl -fsSL https://antigravity.google/cli/install.sh | bash -s -- --dir /opt/retask/bin

USER root

# Playwright: Chromium and its system libraries. Both the playwright package and
# playwright-cli pin a browser build; install each one's so neither downloads a
# browser at first use.
RUN playwright install --with-deps chromium \
 && playwright-cli install-browser chromium \
 && chown -R retask:retask /ms-playwright \
 && rm -rf /var/lib/apt/lists/*

RUN cat >> /etc/bash.bashrc <<'EOF'

# nvm: node is already on PATH via /opt/nvm/current; this adds the nvm command.
export NVM_DIR=/opt/nvm
[ -s "$NVM_DIR/nvm.sh" ] && . "$NVM_DIR/nvm.sh" --no-use
[ -s "$NVM_DIR/bash_completion" ] && . "$NVM_DIR/bash_completion"
EOF

# === full (default target) ===========================================================
FROM full-tools AS full

ARG TOOLSET_VERSION=dev
LABEL org.opencontainers.image.title="retask-vm" \
      org.opencontainers.image.description="Run a Retask Private VM sandbox in Docker: the retask CLI, Claude Code, Codex, Antigravity CLI and common dev tools." \
      org.opencontainers.image.source="https://github.com/nwebxyz/retask-cli" \
      org.opencontainers.image.documentation="https://docs.retask.work/guides/private-vm-docker/" \
      org.opencontainers.image.licenses="MIT" \
      work.retask.toolset.version="${TOOLSET_VERSION}"
ENV RETASK_VM_VARIANT=full

COPY --from=retask-cli --chown=retask:retask /retask /opt/retask/bin/retask
COPY --chmod=0755 entrypoint.sh /usr/local/bin/retask-entrypoint
COPY --chmod=0644 startup.sh /usr/local/share/retask/startup.sh

WORKDIR /home/retask

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/retask-entrypoint"]
