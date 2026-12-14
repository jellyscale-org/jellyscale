# Jellyscale container image and pinned FFmpeg 9.1 test environments.
#   default (jellyscale): production image with the jellyscale binary and FFmpeg 9.1.
#   runtime:              minimal FFmpeg 9.1 + fontconfig + CA certs base.
#   test:                 adds gcc, curl, docker CLI, git, procps, python3 for integration tests.
#   browser:              adds Node.js and Chromium/Firefox libraries for Playwright tests.

FROM docker.io/library/debian:sid-slim@sha256:221cb1673dc474811ff69c5d40750ad1c7043b45df553072709a58328b6a156e AS runtime
ENV DEBIAN_FRONTEND=noninteractive
# The free Intel media driver is amd64-only; elsewhere the VAAPI libraries stay
# and a worker with no usable device keeps the CPU path.
RUN apt-get update \
  && apt-get install -y --no-install-recommends \
    ffmpeg \
    fontconfig \
    fonts-dejavu-core \
    ca-certificates \
    libva2 \
    libva-drm2 \
  && if [ "$(dpkg --print-architecture)" = amd64 ]; then apt-get install -y --no-install-recommends intel-media-va-driver; fi \
  && rm -rf /var/lib/apt/lists/* \
  && ffmpeg -version | head -1 | grep -q '^ffmpeg version 9\.1'

FROM runtime AS test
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

FROM docker.io/library/golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /jellyscale ./cmd/jellyscale

FROM runtime AS jellyscale
COPY --from=build /jellyscale /usr/local/bin/jellyscale
USER 1000:1000
ENTRYPOINT ["jellyscale"]
