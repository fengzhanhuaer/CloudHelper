#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
module=$PWD
version=${CHVR_VERSION:-}
if [[ -z "$version" ]]; then
    version=v0.0.0-dev
    if [[ -r "$module/../version" ]]; then
        version=v$(tr -d '\r\n' < "$module/../version")-dev
    fi
fi
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.+-][a-zA-Z0-9.+-]+)?$ ]]
input=$(realpath "${CHVR_QUIC_INPUTS:?Set CHVR_QUIC_INPUTS to the prepared QUIC sources}")
output=$1
mkdir -p "$output"
output=$(realpath "$output")
jobs="${CHVR_BUILD_JOBS:-$(nproc 2>/dev/null || echo 4)}"

flags='-Os -DNDEBUG -ffunction-sections -fdata-sections'
args=()
profile="native"
if [[ $# -gt 1 ]]; then
    profile="arm"
    compiler=$2
    headers=$3
    openssl=$4
    libraries=$5
    rootfs=$6
    args+=(-DCMAKE_SYSTEM_NAME=Linux -DCMAKE_SYSTEM_PROCESSOR=armv7
        "-DCMAKE_C_COMPILER=$compiler-gcc" "-DCMAKE_CXX_COMPILER=$compiler-g++"
        "-DCHVR_DEP_INCLUDE=$headers" "-DOPENSSL_INCLUDE_DIR=$openssl"
        "-DOPENSSL_SSL_LIBRARY=$libraries/libssl.so" "-DOPENSSL_CRYPTO_LIBRARY=$libraries/libcrypto.so"
        "-DCHVR_JSON_C=$libraries/libjson-c.so"
        "-DCMAKE_EXE_LINKER_FLAGS=-Wl,--gc-sections,-rpath-link,$rootfs/usr/lib:$rootfs/lib")
    flags+=' -march=armv7-a -mfloat-abi=soft'
else
    args+=(-DCHVR_JSON_C=json-c -DCMAKE_EXE_LINKER_FLAGS=-Wl,--gc-sections)
fi

stamp_hash=$(
    {
        printf 'profile=%s\nmodule=%s\nflags=%s\nargs=%s\n' "$profile" "$module" "$flags" "${args[*]}"
        cat tools/prepare-quic.py tools/patch-picoquic.py tools/quic-carrier.cmake tools/build-quic.sh
    } | sha256sum | awk '{print $1}'
)

if [[ -w "$input" ]]; then
    work="$input/work-$profile"
else
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
fi

cmake="$input/tools/bin/cmake"
if [[ -f "$work/.chvr-build-stamp" && "$(cat "$work/.chvr-build-stamp")" == "$stamp_hash" && -f "$work/build/CMakeCache.txt" ]]; then
    "$cmake" -S "$work/picoquic" -B "$work/build" -DCHVR_VERSION="$version"
else
    rm -rf "$work"
    mkdir -p "$work"
    cp -r "$input/picoquic" "$input/picotls" "$work/"
    python3 tools/patch-picoquic.py "$work/picoquic"
    # Brotli certificate compression is disabled on the router.
    sed -i -e '/^FIND_PACKAGE(PkgConfig REQUIRED)$/d' -e '/^PKG_CHECK_MODULES(BROTLI_/d' "$work/picotls/CMakeLists.txt"
    printf '\ninclude("%s/tools/quic-carrier.cmake")\n' "$module" >> "$work/picoquic/CMakeLists.txt"
    "$cmake" -S "$work/picoquic" -B "$work/build" "${args[@]}" -DCHVR_ROOT="$module" -DCHVR_VERSION="$version" \
        -DCMAKE_BUILD_TYPE=Release "-DCMAKE_C_FLAGS_RELEASE=$flags" -DCMAKE_SKIP_RPATH=ON \
        -DBUILD_TESTING=OFF -DBUILD_DEMO=OFF -DBUILD_LOGREADER=OFF -DBUILD_PQBENCH=OFF -DBUILD_PICO_SIM=OFF \
        -DBUILD_HTTP=ON -DPICOQUIC_FETCH_PTLS=ON "-DFETCHCONTENT_SOURCE_DIR_PICOTLS=$work/picotls" \
        -DWITH_FUSION=OFF -DWITH_DTRACE=OFF -DWITH_AEGIS=OFF
    printf '%s\n' "$stamp_hash" > "$work/.chvr-build-stamp"
fi

"$cmake" --build "$work/build" --parallel "$jobs" --target quic-carrier
if [[ $# -gt 1 ]]; then
    "$compiler-strip" -o "$output/quic-carrier" "$work/build/quic-carrier"
    {
        printf 'picoquic\n'
        cat "$work/picoquic/LICENSE"
        printf '\npicotls\n'
        sed -n '2,/^ \*\//{ /^ \*\//d; s/^ \* *//; p; }' "$work/picotls/lib/picotls.c"
        printf '\npicotls minicrypto dependencies\n'
        cat "$work/picotls/deps/cifra/COPYING" "$work/picotls/deps/micro-ecc/LICENSE.txt"
    } > "$output/quic-carrier-notices.txt"
else
    cp "$work/build/quic-carrier" "$output/quic-carrier"
fi
