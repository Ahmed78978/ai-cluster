#!/bin/sh
set -eu

runtime=
backend=auto
install_deps=0
deps_only=0
while [ "$#" -gt 0 ]; do
    case "$1" in
        --runtime) runtime=${2:?Missing runtime directory}; shift 2 ;;
        --backend) backend=${2:?Missing backend}; shift 2 ;;
        --install-deps) install_deps=1; shift ;;
        --deps-only) deps_only=1; shift ;;
        *) printf 'Usage: %s --runtime directory [--backend auto|cpu|vulkan|cuda] [--install-deps]\n' "$0" >&2; exit 2 ;;
    esac
done
case "$backend" in auto|cpu|vulkan|cuda) ;; *) printf 'Unknown backend: %s\n' "$backend" >&2; exit 2 ;; esac

install_dependencies() {
    [ "$(id -u)" -eq 0 ] || { printf 'Use sudo with --install-deps.\n' >&2; return 1; }
    [ -r /etc/os-release ] || { printf 'Package setup requires Ubuntu or Debian.\n' >&2; return 1; }
    . /etc/os-release
    case "${ID:-}" in ubuntu|debian) ;; *) printf 'Install required runtime libraries with your distro package manager.\n' >&2; return 1 ;; esac
    apt-get update || return 1
    ssl=libssl3
    if apt-cache show libssl3t64 2>/dev/null | grep -q '^Package: libssl3t64$'; then ssl=libssl3t64; fi
    set -- libgcc-s1 libstdc++6 libgomp1 "$ssl"
    case "$backend" in auto|vulkan) set -- "$@" libvulkan1 ;; esac
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$@"
}

if [ "$deps_only" -eq 1 ]; then
    [ "$install_deps" -eq 1 ] || { printf 'Package setup requires --install-deps.\n' >&2; exit 2; }
    install_dependencies
    exit
fi
[ -n "$runtime" ] && [ -x "$runtime/llama-server" ] && [ -x "$runtime/ggml-rpc-server" ] || {
    printf 'Provide a runtime directory containing executable llama-server and ggml-rpc-server.\n' >&2; exit 1;
}
command -v ldd >/dev/null || { printf 'A glibc Linux distribution (2.34+) with ldd is required for this runtime.\n' >&2; exit 1; }
runtime=$(CDPATH='' cd -- "$runtime" && pwd)
export LD_LIBRARY_PATH="$runtime${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"

find_missing_libraries() {
    for binary in "$runtime/llama-server" "$runtime/ggml-rpc-server" "$runtime/libllama-server-impl.so" \
        "$runtime/libggml-vulkan.so" "$runtime/libggml-cuda.so"; do
        [ -f "$binary" ] || continue
        result=$(ldd "$binary" 2>&1) || true
        printf '%s\n' "$result" | grep -E 'not found|not a dynamic executable|No such file|Permission denied' || true
    done | sort -u
}

missing=$(find_missing_libraries)
if [ -n "$missing" ] && [ "$install_deps" -eq 1 ]; then
    install_dependencies
    missing=$(find_missing_libraries)
fi
if [ -n "$missing" ]; then
    printf 'Runtime dependencies are missing:\n%s\n' "$missing" >&2
    printf 'Ubuntu/Debian users can retry with --install-deps. A compatible GPU driver is installed separately.\n' >&2
    exit 1
fi
if ! devices=$("$runtime/llama-server" --list-devices 2>&1); then
    printf 'llama-server could not start. Check the runtime libraries and GPU driver:\n%s\n' "$devices" >&2
    exit 1
fi
if ! help=$("$runtime/ggml-rpc-server" --help 2>&1) || ! printf '%s\n' "$help" | grep -q -e '--port'; then
    printf 'ggml-rpc-server could not start:\n%s\n' "$help" >&2
    exit 1
fi
if printf '%s\n' "$devices" | grep -Ei '^[[:space:]]*(Vulkan|CUDA)[0-9]+:' | grep -Eiv 'llvmpipe|lavapipe|software rasterizer' >/dev/null; then
    printf 'Runtime check passed. A GPU was detected in this Linux session.\n'
elif [ "$backend" = vulkan ] || [ "$backend" = cuda ]; then
    printf 'No usable GPU detected by the selected backend. Check the GPU driver.\n%s\n' "$devices" >&2
    exit 1
else
    printf 'Runtime check passed in CPU mode. A GPU was not detected by this backend.\n'
fi
