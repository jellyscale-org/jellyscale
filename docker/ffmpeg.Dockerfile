# Immutable FFmpeg 9.1 base images published to GHCR by
# .github/workflows/ffmpeg-images.yml and pinned by digest in Dockerfile and
# test/ffmpeg.sh.
#
#   runtime: minimal FFmpeg 9.1 + fontconfig + CA certs base for production.
#   test:    adds gcc, curl, docker CLI, git, procps, python3 for integration tests.
#   browser: adds Node.js and Chromium/Firefox libraries for Playwright tests.

FROM docker.io/library/debian:sid-slim@sha256:519babd7eb8bea95d110bfcd2c322c1a4ddb453dcba0aec454073917eec5d28a AS runtime
LABEL org.opencontainers.image.source="https://github.com/jellyscale-org/jellyscale"
LABEL org.opencontainers.image.description="Minimal Debian runtime with FFmpeg 9.1, the non-free Intel VAAPI driver, fontconfig, and CA certificates for Jellyscale."
ENV DEBIAN_FRONTEND=noninteractive
# The non-free Intel media driver is amd64-only; elsewhere the VAAPI libraries
# stay and a worker with no usable device keeps the CPU path.
RUN if [ "$(dpkg --print-architecture)" = amd64 ]; then \
    sed -i 's/^Components: main$/Components: main non-free/' /etc/apt/sources.list.d/debian.sources; \
  fi \
  && apt-get update \
  && apt-get install -y --no-install-recommends \
    ffmpeg \
    fontconfig \
    fonts-dejavu-core \
    ca-certificates \
    libva2 \
    libva-drm2 \
  && if [ "$(dpkg --print-architecture)" = amd64 ]; then apt-get install -y --no-install-recommends intel-media-va-driver-non-free; fi \
  && rm -rf /var/lib/apt/lists/* \
  && ffmpeg -version | head -1 | grep -q '^ffmpeg version 9\.1'

FROM runtime AS test
LABEL org.opencontainers.image.description="Jellyscale FFmpeg 9.1 integration test environment."
RUN apt-get update \
  && apt-get install -y --no-install-recommends \
    gcc \
    libc6-dev \
    curl \
    docker-cli \
    procps \
    git \
    python3 \
  && rm -rf /var/lib/apt/lists/*

FROM test AS browser
LABEL org.opencontainers.image.description="Jellyscale FFmpeg 9.1 browser test environment for Playwright Chromium and Firefox."
RUN apt-get update \
  && apt-get install -y --no-install-recommends \
    nodejs \
    npm \
    libasound2t64 \
    libatk-bridge2.0-0t64 \
    libatk1.0-0t64 \
    libatspi2.0-0t64 \
    libcairo2 \
    libcups2t64 \
    libdbus-1-3 \
    libdbus-glib-1-2 \
    libdrm2 \
    libgbm1 \
    libglib2.0-0t64 \
    libgtk-3-0t64 \
    libnspr4 \
    libnss3 \
    libpango-1.0-0 \
    libx11-6 \
    libx11-xcb1 \
    libxcb1 \
    libxcomposite1 \
    libxcursor1 \
    libxdamage1 \
    libxext6 \
    libxfixes3 \
    libxi6 \
    libxkbcommon0 \
    libxrandr2 \
    libxrender1 \
    libxt6t64 \
    libxtst6 \
  && rm -rf /var/lib/apt/lists/*
