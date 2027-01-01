# Bosun machine images for Berth sandboxes: bosund with exactly one agent CLI.
#
#   docker buildx build --platform linux/amd64 --target claude-code images/sandbox-bosun
#   docker buildx build --platform linux/amd64 --target codex       images/sandbox-bosun
#
# linux/amd64 only. Everything is installed under /usr/local and /opt: Berth mounts the sandbox
# volume over /home/user, which hides whatever the image has there.

ARG UBUNTU_IMAGE=ubuntu:24.04

FROM ${UBUNTU_IMAGE} AS fetch
ARG TARGETARCH
RUN [ "${TARGETARCH:-amd64}" = "amd64" ] || { echo "only linux/amd64 is supported" >&2; exit 1; }
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
# verify-npm FILE INTEGRITY: checks an npm "sha512-<base64>" integrity value.
RUN printf '%s\n' '#!/bin/sh' 'set -eu' \
      'want="$(printf %s "${2#sha512-}" | base64 -d | od -An -v -tx1 | tr -d " \n")"' \
      'printf "%s  %s\n" "$want" "$1" | sha512sum -c -' > /usr/local/bin/verify-npm \
    && chmod 0755 /usr/local/bin/verify-npm
WORKDIR /fetch

FROM fetch AS fetch-bosun
ARG BOSUN_VERSION=0.1.18
ARG BOSUN_SHA256=baefa89892c176d8d433b40b1e7af3c9439a50cb38cec9c3aaaf10de85f4f525
RUN curl -fsSL --retry 3 -o bosun.tar.gz "https://github.com/bosun-hq/bosun/releases/download/v${BOSUN_VERSION}/bosun-${BOSUN_VERSION}-linux-x64.tar.gz" \
    && echo "${BOSUN_SHA256}  bosun.tar.gz" | sha256sum -c - \
    && mkdir -p /out/usr/local/bin /out/usr/local/share/licenses/bosun \
    && tar -xzf bosun.tar.gz --no-same-owner -C /out/usr/local/bin bosun \
    && chmod 0755 /out/usr/local/bin/bosun \
    && curl -fsSL --retry 3 -o /out/usr/local/share/licenses/bosun/LICENSE "https://raw.githubusercontent.com/bosun-hq/bosun/v${BOSUN_VERSION}/LICENSE" \
    && echo "Source: https://github.com/bosun-hq/bosun/tree/v${BOSUN_VERSION}" > /out/usr/local/share/licenses/bosun/SOURCE

FROM fetch AS fetch-claude-code
ARG CLAUDE_CODE_VERSION=2.1.358
ARG CLAUDE_CODE_INTEGRITY=sha512-hJzq7K+oWwLZAe6VlpCAvk2WE3ZQKybzSveBE3a+9VD5ICQHkoc+J5wu1aiabJuTafMImHES9i9CQYI6LfF1KA==
RUN curl -fsSL --retry 3 -o claude.tgz "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-x64/-/claude-code-linux-x64-${CLAUDE_CODE_VERSION}.tgz" \
    && verify-npm claude.tgz "${CLAUDE_CODE_INTEGRITY}" \
    && tar -xzf claude.tgz --no-same-owner \
    && mkdir -p /out/usr/local/bin /out/usr/local/share/licenses/claude-code \
    && install -m 0755 package/claude /out/usr/local/bin/claude \
    && install -m 0644 package/LICENSE.md /out/usr/local/share/licenses/claude-code/LICENSE.md

FROM fetch AS fetch-codex
ARG CODEX_VERSION=0.180.0
ARG CODEX_INTEGRITY=sha512-J4NDVus5omTCK+onN+a8KFUcXmP2ddc3FB/FPikrGQfIU5eJyMZ/5gu5bvp49+9pbbvx2YwO6VDMqmT+arcyQg==
# Codex finds its helpers relative to its own binary, so the vendor directory keeps its layout.
# codex-resources/voice is speech input, which a machine without audio cannot use.
RUN curl -fsSL --retry 3 -o codex.tgz "https://registry.npmjs.org/@openai/codex/-/codex-${CODEX_VERSION}-linux-x64.tgz" \
    && verify-npm codex.tgz "${CODEX_INTEGRITY}" \
    && tar -xzf codex.tgz --no-same-owner \
    && rm -rf package/vendor/x86_64-unknown-linux-musl/codex-resources/voice \
    && mkdir -p /out/opt/codex/vendor /out/usr/local/bin /out/usr/local/share/licenses/codex /out/etc/codex \
    && mv package/vendor/x86_64-unknown-linux-musl /out/opt/codex/vendor/ \
    && ln -s /opt/codex/vendor/x86_64-unknown-linux-musl/bin/codex /out/usr/local/bin/codex \
    && curl -fsSL --retry 3 -o /out/usr/local/share/licenses/codex/LICENSE "https://raw.githubusercontent.com/openai/codex/rust-v${CODEX_VERSION}/LICENSE" \
    && curl -fsSL --retry 3 -o /out/usr/local/share/licenses/codex/NOTICE "https://raw.githubusercontent.com/openai/codex/rust-v${CODEX_VERSION}/NOTICE" \
    && echo 'check_for_update_on_startup = false' > /out/etc/codex/config.toml

FROM ${UBUNTU_IMAGE} AS base
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
      bash ca-certificates curl git openssh-client procps ripgrep \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/* /var/log/apt /var/log/dpkg.log \
    && userdel -r ubuntu \
    && groupadd -g 1000 user \
    && useradd -m -u 1000 -g 1000 -s /bin/bash user
COPY --from=fetch-bosun /out/ /
ENV HOME=/home/user \
    LANG=C.UTF-8
WORKDIR /home/user
CMD ["/bin/bash"]

FROM base AS claude-code
COPY --from=fetch-claude-code /out/ /
# The image is replaced as a whole; an updater would install into the user's volume.
ENV DISABLE_AUTOUPDATER=1 \
    DISABLE_UPDATES=1
USER 1000:1000

FROM base AS codex
RUN apt-get update && apt-get install -y --no-install-recommends bubblewrap \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/* /var/log/apt /var/log/dpkg.log
COPY --from=fetch-codex /out/ /
USER 1000:1000
