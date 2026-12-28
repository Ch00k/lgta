# The image that agents run in. Its tag is a hash of this file, so every change here gives a new image.

# Agents that are npm packages need Node.js. The digest covers amd64 and arm64.
FROM node:24-trixie-slim@sha256:fc3d17e5f2086c620cceb5410af6a7b1e44e6e3079865fbd991101784c896fe6

RUN apt-get update \
    && apt-get install --yes --no-install-recommends ca-certificates curl fd-find git ripgrep \
    && rm -rf /var/lib/apt/lists/*

# The reviewed code can contain a bare repository, whose configuration can start programs. Git then uses one only when a
# command names it.
RUN git config --system safe.bareRepository explicit

# A container runs with the user id of whoever started lgta, so everything here has to work for any user. The home
# directory is empty and in memory at run time.
ENV HOME=/home/agent
RUN mkdir --mode 1777 /home/agent

# Each agent has its own layer and a pinned version, because lgta reads its output. None may install what is newest at
# the time of the build: nobody has tested that, and it would run next to a credential.

# Claude Code. A new version needs new checksums, which are under "linux-x64" and "linux-arm64" in
# https://downloads.claude.ai/claude-code-releases/VERSION/manifest.json.
RUN version=2.1.358 \
    && case "$(uname -m)" in \
        x86_64) platform=linux-x64 \
            checksum=b4867406bbf4053e627d466a46dde08b509962e4f0cd240deefc08ed440617d5 ;; \
        aarch64) platform=linux-arm64 \
            checksum=8e28298e689f84b8fbe66f09ecf9acade601a50383a2bf4631bb33dd1c21c401 ;; \
        *) echo "Claude Code does not run on $(uname -m)" >&2; exit 1 ;; \
    esac \
    && curl --fail --silent --show-error --output /usr/local/bin/claude \
        "https://downloads.claude.ai/claude-code-releases/$version/$platform/claude" \
    && echo "$checksum  /usr/local/bin/claude" | sha256sum --check \
    && chmod 755 /usr/local/bin/claude \
    && claude --version \
    && rm -rf /tmp/* /home/agent/.[!.]*

# Codex. A new version needs a later date: npm installs nothing that was published after it, also no dependency.
RUN npm install --global --no-fund --no-audit --before 2026-12-24 @openai/codex@0.180.0 \
    && codex --version \
    && rm -rf /tmp/* /home/agent/.[!.]*

# pi. A new version needs a later date, as for Codex. It finds files with fd-find.
RUN npm install --global --ignore-scripts --no-fund --no-audit --before 2026-12-24 \
        @earendil-works/pi-coding-agent@1.11.0 \
    && pi --version \
    && rm -rf /tmp/* /home/agent/.[!.]*

USER nobody
