#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
sdk_root="${CHVR_CI_SDK:?Set CHVR_CI_SDK to the prepared public SDK}"
build_version="${CHVR_VERSION:?Set CHVR_VERSION to the release tag}"
[[ "$build_version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.+-][a-zA-Z0-9.+-]+)?$ ]]
jobs="${CHVR_BUILD_JOBS:-$(nproc 2>/dev/null || echo 4)}"
export CHVR_BUILD_JOBS="$jobs"
sdk="$sdk_root/toolchain"
rootfs="$sdk_root/rootfs/ax56uv2"
export CHVR_QUIC_INPUTS="${CHVR_QUIC_INPUTS:-$PWD/bin/quic-inputs}"
python3 tools/prepare-quic.py "$CHVR_QUIC_INPUTS"
bash tools/build-quic.sh bin/native
make -j"$jobs" VERSION="$build_version" \
    all bin/native/test-core bin/native/test-tcp-window \
    bin/native/test-tls-connect bin/native/test-transport \
    bin/native/test-platform-command bin/native/test-addresses bin/native/test-telemetry \
    bin/native/test-cache bin/native/test-upgrade bin/native/test-httpd-profile \
    bin/native/test-httpd-access bin/native/httpd-fixture bin/native/test-carrier \
    bin/native/test-measure bin/native/test-path-selection bin/native/test-network-monitor \
    bin/native/test-dns-filter bin/native/test-external-speed bin/native/test-observe \
    bin/native/test-camouflage bin/native/test-exits bin/native/test-policy-update \
    bin/native/test-control bin/native/test-mapping bin/native/test-dns \
    bin/native/test-dataplane bin/native/test-routes bin/native/test-tls-proxy \
    bin/native/test-tcp-close bin/native/test-tx bin/native/test-controller-link
bin/native/test-core
bin/native/test-tcp-window
python3 tests/test_tls_connect.py
python3 tests/test_transport.py
bin/native/test-dns-filter
bin/native/test-path-selection
bin/native/test-external-speed
bin/native/test-observe
bin/native/test-network-monitor
python3 tests/test_camouflage.py
bin/native/test-platform-command
bin/native/test-addresses
bin/native/test-telemetry
bin/native/test-cache
mkdir -p artifacts
bin/native/test-telemetry --json > artifacts/telemetry-fixture.json
for target in exits policy-update mapping dns dataplane tls-proxy tcp-close tx;do bin/native/test-$target;done
python3 tests/test_tx.py
CHVR_DISPOSABLE_TEST=1 python3 tests/test_control.py
CHVR_DISPOSABLE_TEST=1 CHVR_TEST_IPV6=1 python3 tests/test_control.py
python3 tests/test_routes.py
bin/native/test-measure
bin/native/test-httpd-profile
bin/native/test-httpd-access
bin/native/cloudhelper-router-plugin --check-httpd bin/native/httpd-fixture
python3 tests/test_upgrade.py
CHVR_TEST_IPV6=1 python3 tests/test_upgrade.py
python3 tests/test_controller_link.py
python3 tests/test_service.py bin/native/cloudhelper-router-plugin
python3 tests/test_httpd_bridge.py
export LD_LIBRARY_PATH="$sdk/lib"
mkdir -p "$sdk_root/link"
for spec in 'curl libcurl.so.4' 'ssl libssl.so.1.1' 'crypto libcrypto.so.1.1' 'json-c libjson-c.so.2';do
    read -r name library <<< "$spec"
    target=$(find "$rootfs/usr/lib" "$rootfs/lib" -name "$library" -print -quit)
    test -n "$target"
    ln -sfn "$target" "$sdk_root/link/lib$name.so"
done
bash tools/build-quic.sh bin/arm "$sdk/bin/arm-buildroot-linux-gnueabi" \
    "$sdk_root/include" "$sdk_root/openssl/include" "$sdk_root/link" "$rootfs"
make -j"$jobs" BUILD=bin/arm VERSION="$build_version" CC="$sdk/bin/arm-buildroot-linux-gnueabi-gcc" \
    CFLAGS='-Os -g -std=c99 -Wall -Wextra -Werror -Wformat=2 -fstack-protector-strong -march=armv7-a -mfloat-abi=soft' \
    DEP_CPPFLAGS="-I$sdk_root/include -I$sdk_root/openssl/include" \
    DEP_LDFLAGS="-L$sdk_root/link -Wl,-rpath-link,$rootfs/usr/lib:$rootfs/lib" \
    all bin/arm/test-core bin/arm/httpd-fixture bin/arm/test-carrier bin/arm/test-tcp-close bin/arm/test-httpd-access bin/arm/test-platform-command bin/arm/test-network-monitor
"$sdk/bin/arm-buildroot-linux-gnueabi-strip" bin/arm/cloudhelper-router-plugin bin/arm/httpd-bridge.so
unset LD_LIBRARY_PATH
check_profile() {
    local profile=$1
    python3 tools/check-stock-runtime.py "$sdk_root/rootfs/$profile" --profile "$profile" \
        --baseline "ci-inputs.lock.json:$profile" --readelf "$sdk/bin/arm-buildroot-linux-gnueabi-readelf"
    qemu-arm -L "$sdk_root/rootfs/$profile" -E LD_LIBRARY_PATH=/usr/lib:/lib bin/arm/test-tcp-close
    qemu-arm -L "$sdk_root/rootfs/$profile" -E LD_LIBRARY_PATH=/usr/lib:/lib bin/arm/test-httpd-access
    qemu-arm -L "$sdk_root/rootfs/$profile" -E LD_LIBRARY_PATH=/usr/lib:/lib bin/arm/test-platform-command
    qemu-arm -L "$sdk_root/rootfs/$profile" -E LD_LIBRARY_PATH=/usr/lib:/lib bin/arm/test-network-monitor --empty-tasks
}
pids=()
for profile in ax56uv2 ax56uv2-koolshare be86u be86u-koolcenter;do
    check_profile "$profile" &
    pids+=($!)
done
for pid in "${pids[@]}";do
    wait "$pid"
done
# BE86U remains an ABI compatibility fixture, but is no longer released.
"$sdk/bin/arm-buildroot-linux-gnueabi-readelf" -h bin/arm/quic-carrier
for profile in ax56uv2 ax56uv2-koolshare; do
    python3 tools/check-elf-deps.py bin/arm/quic-carrier "$sdk_root/rootfs/$profile" \
        --readelf "$sdk/bin/arm-buildroot-linux-gnueabi-readelf"
    qemu-arm -L "$sdk_root/rootfs/$profile" -E LD_LIBRARY_PATH=/usr/lib:/lib bin/arm/quic-carrier --version
done
python3 tools/package-jffs.py --profile ax56uv2
