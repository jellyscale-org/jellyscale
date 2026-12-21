#!/bin/sh
# Builds Tesseract for $TARGETARCH into /out/bin from the sources the Dockerfile
# fetched and checked. Leptonica has no image codecs, because a picture reaches
# Tesseract as a PGM and as nothing else; Tesseract has no OpenMP, so it is one
# thread whatever the environment says, and no libcurl or libarchive, so it reads
# no URL or archive. The binary is fully static, so the runtime image needs none
# of the build's libraries and none can differ from them. A build for the other
# architecture than the machine's is a cross-compile: compiling Tesseract under
# emulation takes far too long.
set -eu

case "$TARGETARCH" in
amd64) triple=x86_64-linux-gnu package=x86-64-linux-gnu ;;
arm64) triple=aarch64-linux-gnu package=aarch64-linux-gnu ;;
*) echo "no Tesseract build for $TARGETARCH" >&2; exit 1 ;;
esac

compiler=g++
host=
if [ "$(dpkg --print-architecture)" != "$TARGETARCH" ]; then
  compiler="g++-$package"
  host="--host=$triple"
fi
apt-get update
apt-get install -y --no-install-recommends autoconf automake libtool make pkgconf "$compiler"

flags="-O2 -g0 -ffile-prefix-map=/src=."
mkdir -p /src/leptonica /src/tesseract
tar -xzf /src/leptonica.tar.gz -C /src/leptonica --strip-components=1
tar -xzf /src/tesseract.tar.gz -C /src/tesseract --strip-components=1

cd /src/leptonica
./configure $host --prefix=/opt/leptonica --disable-shared --enable-static --disable-programs \
  --without-zlib --without-libpng --without-jpeg --without-giflib --without-libtiff \
  --without-libwebp --without-libwebpmux --without-libopenjpeg CFLAGS="$flags"
make -j"$(nproc)"
make install

cd /src/tesseract
./autogen.sh
PKG_CONFIG_PATH=/opt/leptonica/lib/pkgconfig ./configure $host --disable-shared --enable-static \
  --disable-openmp --disable-graphics --disable-doc --without-archive --without-curl \
  CFLAGS="$flags" CXXFLAGS="$flags"
make -j"$(nproc)" LDFLAGS=-all-static
mkdir -p /out/bin
"${triple}-strip" -o /out/bin/tesseract tesseract

# The binary holds Tesseract and Leptonica, and the terms of both ask that their
# license texts go with it. Tesseract has no NOTICE file; its AUTHORS name the
# licensors that its license text leaves blank.
install -D -m 0644 /src/tesseract/LICENSE /out/doc/tesseract/copyright
install -D -m 0644 /src/tesseract/AUTHORS /out/doc/tesseract/AUTHORS
install -D -m 0644 /src/leptonica/leptonica-license.txt /out/doc/leptonica/copyright
