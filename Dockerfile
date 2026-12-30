# Jellyscale container image and pinned FFmpeg 9.1 test environments.
#   default (jellyscale): production image with the jellyscale binary and FFmpeg 9.1.
#   runtime:              minimal FFmpeg 9.1 + Tesseract 5.5 + fontconfig + CA certs base.
#   test:                 adds gcc, curl, docker CLI, git, procps, python3 for integration tests.
#   browser:              adds Node.js and Chromium/Firefox libraries for Playwright tests.

# Tesseract and the Latin language packs a worker reads picture subtitles with,
# built from pinned upstream sources (docker/tesseract.sh) on the build machine
# whatever the target, and checked against the checksums here. The runtime image
# takes the binary, the packs and their license texts, and none of the build
# tools. Debian's own tesseract packages are not used.
FROM --platform=$BUILDPLATFORM docker.io/library/debian:sid-slim@sha256:519babd7eb8bea95d110bfcd2c322c1a4ddb453dcba0aec454073917eec5d28a AS tesseract
ARG TARGETARCH
ARG LEPTONICA_VERSION=1.87.0
ARG TESSERACT_VERSION=5.5.6
ARG TESSDATA_COMMIT=87416418657359cb625c412a48b6e1d6d41c29bd
ENV DEBIAN_FRONTEND=noninteractive
ADD --checksum=sha256:c73363397f96eb1295602bf44d708a994ad42046c791bf03ea0505d829bdb6a7 https://github.com/DanBloomberg/leptonica/releases/download/${LEPTONICA_VERSION}/leptonica-${LEPTONICA_VERSION}.tar.gz /src/leptonica.tar.gz
ADD --checksum=sha256:0344a7f4dee60cb59aa3898537db71e704657e7ed5d1ab3d4abf21f15c8a6cdd https://github.com/tesseract-ocr/tesseract/archive/refs/tags/${TESSERACT_VERSION}.tar.gz /src/tesseract.tar.gz
COPY --chmod=0755 docker/tesseract.sh /usr/local/bin/tesseract.sh
RUN tesseract.sh
# One pack for each language of media.OCRPack; Norwegian's one covers Bokmål and Nynorsk.
# The directory first: an ADD with a mode gives the directory it creates that mode too.
RUN mkdir -p /out/tessdata /out/doc/tessdata-fast
ADD --checksum=sha256:acb1fd074487a31d1294fcdfd7d7c673467ffd8aeacb2ccd61ebcbf04eb4e2fa --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/dan.traineddata /out/tessdata/dan.traineddata
ADD --checksum=sha256:19d219bbb6672c869d20a9636c6816a81eb9a71796cb93ebe0cb1530e2cdb22d --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/deu.traineddata /out/tessdata/deu.traineddata
ADD --checksum=sha256:7d4322bd2a7749724879683fc3912cb542f19906c83bcc1a52132556427170b2 --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/eng.traineddata /out/tessdata/eng.traineddata
ADD --checksum=sha256:61a04cd62b507c3d9ae0e1cda399e6715ebf49dea9df47897c8acdcd3bd3e13c --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/fin.traineddata /out/tessdata/fin.traineddata
ADD --checksum=sha256:ced037562e8c80c13122dece28dd477d399af80911a28791a66a63ac1e3445ca --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/fra.traineddata /out/tessdata/fra.traineddata
ADD --checksum=sha256:b8f89e1e785118dac4d51ae042c029a64edb5c3ee42ef73027a6d412748d8827 --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/ita.traineddata /out/tessdata/ita.traineddata
ADD --checksum=sha256:ced0e5e046a84c908a6aa7accbef9a232c4a5d9a8276691b81c6ee64d02963f6 --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/nld.traineddata /out/tessdata/nld.traineddata
ADD --checksum=sha256:0451eb4f8049ae78196806bf878a389a2f40f1386fe038568cf4441226ba6ef2 --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/nor.traineddata /out/tessdata/nor.traineddata
ADD --checksum=sha256:c4932b937207a9514b7514d518b931a99938c02a28a5a5a553f8599ed58b7deb --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/por.traineddata /out/tessdata/por.traineddata
ADD --checksum=sha256:6f2e04d02774a18f01bed44b1111f2cd7f3ba7ac9dc4373cd3f898a40ea6b464 --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/spa.traineddata /out/tessdata/spa.traineddata
ADD --checksum=sha256:f7304988d41f833efebcc2d529df54b1903ecebbc3da1faabd19a0fddd4fe586 --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/swe.traineddata /out/tessdata/swe.traineddata
# The packs' license (Apache-2.0), which asks that a copy go with them.
ADD --checksum=sha256:cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30 --chmod=0644 https://raw.githubusercontent.com/tesseract-ocr/tessdata_fast/${TESSDATA_COMMIT}/LICENSE /out/doc/tessdata-fast/copyright

FROM docker.io/library/debian:sid-slim@sha256:519babd7eb8bea95d110bfcd2c322c1a4ddb453dcba0aec454073917eec5d28a AS runtime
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
COPY --from=tesseract /out/bin/tesseract /usr/local/bin/tesseract
COPY --from=tesseract /out/tessdata /usr/local/share/tessdata
COPY --from=tesseract /out/doc /usr/share/doc
# One thread and no URL or archive input are built in, not asked for: nothing
# but the version and the CPU's own features is to be listed.
RUN tesseract --version 2>&1 | head -1 | grep -q '^tesseract 5\.5\.6$' \
  && ! tesseract --version 2>&1 | grep -Eq 'OpenMP|libarchive|libcurl'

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
