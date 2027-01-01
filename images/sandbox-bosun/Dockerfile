# Bosun machine images for Berth sandboxes: bosund for exactly one agent CLI.
#
#   docker buildx build --platform linux/amd64 --target claude-code images/sandbox-bosun
#   docker buildx build --platform linux/amd64 --target codex       images/sandbox-bosun
#
# The versions below are defaults for a local build. Published images get the newest releases from
# latest.sh, every day and with every push (.github/workflows/sandbox-images.yml).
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
    && mkdir -p /out/usr/local/lib/bosun /out/usr/local/share/licenses/bosun \
    && tar -xzf bosun.tar.gz --no-same-owner -C /out/usr/local/lib/bosun bosun \
    && chmod 0755 /out/usr/local/lib/bosun/bosun \
    && echo "${BOSUN_VERSION}" > /out/usr/local/lib/bosun/VERSION \
    && curl -fsSL --retry 3 -o /out/usr/local/share/licenses/bosun/LICENSE "https://raw.githubusercontent.com/bosun-hq/bosun/v${BOSUN_VERSION}/LICENSE" \
    && echo "Source: https://github.com/bosun-hq/bosun/tree/v${BOSUN_VERSION}" > /out/usr/local/share/licenses/bosun/SOURCE

FROM fetch AS fetch-codex
ARG CODEX_VERSION=0.180.0
ARG CODEX_INTEGRITY=sha512-J4NDVus5omTCK+onN+a8KFUcXmP2ddc3FB/FPikrGQfIU5eJyMZ/5gu5bvp49+9pbbvx2YwO6VDMqmT+arcyQg==
# Codex finds its helpers relative to its own binary, so the vendor directory keeps its layout.
# codex-resources/voice is speech input, which a machine without audio cannot use.
RUN curl -fsSL --retry 3 -o codex.tgz "https://registry.npmjs.org/@openai/codex/-/codex-${CODEX_VERSION}-linux-x64.tgz" \
    && verify-npm codex.tgz "${CODEX_INTEGRITY}" \
    && tar -xzf codex.tgz --no-same-owner \
    && rm -rf package/vendor/x86_64-unknown-linux-musl/codex-resources/voice \
    && mkdir -p /out/opt/codex/vendor /out/usr/local/share/licenses/codex /out/etc/codex \
    && mv package/vendor/x86_64-unknown-linux-musl /out/opt/codex/vendor/ \
    && echo "${CODEX_VERSION}" > /out/opt/codex/VERSION \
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
ENV HOME=/home/user \
    LANG=C.UTF-8
WORKDIR /home/user
CMD ["/bin/bash"]

# Claude Code is proprietary, so it is not in the image: at every start of bosund the machine gets
# the latest version from Anthropic's npm package and keeps it on the sandbox volume.
FROM base AS claude-code
COPY --from=fetch-bosun /out/ /
COPY --chmod=0755 common/install-program /usr/local/lib/berth/
COPY --chmod=0755 common/bosun /usr/local/bin/
COPY --chmod=0755 claude-code/ /usr/local/bin/
# install-program upgrades it; the built-in updater would install a second copy elsewhere.
ENV DISABLE_AUTOUPDATER=1 \
    DISABLE_UPDATES=1
USER 1000:1000

FROM base AS codex
RUN apt-get update && apt-get install -y --no-install-recommends bubblewrap \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/* /var/log/apt /var/log/dpkg.log
COPY --from=fetch-bosun /out/ /
COPY --chmod=0755 common/install-program /usr/local/lib/berth/
COPY --chmod=0755 common/bosun codex/ /usr/local/bin/
COPY --from=fetch-codex /out/ /
USER 1000:1000
