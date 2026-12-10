#!/bin/sh
set -eu

backend=auto
target=./runtime
while [ "$#" -gt 0 ]; do
    case "$1" in
        --backend) backend=${2:?Missing backend}; shift 2 ;;
        --destination) target=${2:?Missing destination}; shift 2 ;;
        *) printf 'Usage: %s [--backend auto|cpu|vulkan|cuda] [--destination directory]\n' "$0" >&2; exit 2 ;;
    esac
done
case "$backend" in auto|cpu|vulkan|cuda) ;; *) printf 'Unknown backend: %s\n' "$backend" >&2; exit 2 ;; esac
[ "$(uname -sm)" = 'Linux x86_64' ] || { printf 'This runtime package requires x64 Linux.\n' >&2; exit 1; }
script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
manifest="$script_dir/runtime-assets.tsv"
IFS= read -r tag < "$manifest"
mkdir -p -- "$(dirname -- "$target")"
parent=$(CDPATH='' cd -- "$(dirname -- "$target")" && pwd)
target="$parent/$(basename -- "$target")"
[ ! -e "$target" ] && [ ! -L "$target" ] || { printf 'Runtime destination already exists: %s\n' "$target" >&2; exit 1; }
staging=$(mktemp -d "$parent/.aicluster-download.XXXXXX")
trap 'rm -rf -- "$staging"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

download() {
    if command -v curl >/dev/null 2>&1; then
        curl --proto '=https' --fail --location --silent --show-error --retry 2 --output "$2" "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget --https-only --quiet --output-document="$2" "$1"
    else
        printf 'Use a staged runtime directory, or install curl or wget to download the engine.\n' >&2
        return 1
    fi
}

prepare() {
    kind=$1
    unpack="$staging/unpack-$kind"
    payload="$staging/runtime-$kind"
    mkdir -- "$unpack" "$payload" || return 1
    while IFS=' ' read -r platform hash file; do
        [ "$platform" = "linux-$kind" ] || continue
        archive="$staging/$file"
        printf 'Downloading %s\n' "$file"
        download "https://github.com/ggml-org/llama.cpp/releases/download/$tag/$file" "$archive" || return 1
        printf '%s  %s\n' "$hash" "$archive" | sha256sum --check --status || {
            printf 'Checksum mismatch for %s\n' "$file" >&2; return 1;
        }
        tar -xzf "$archive" -C "$unpack" --no-same-owner --no-same-permissions || return 1
    done < "$manifest"

    engine=$(find "$unpack" -name llama-server -type f -print -quit)
    [ -n "$engine" ] || { printf 'llama-server missing from package.\n' >&2; return 1; }
    cp -a -- "$(dirname -- "$engine")/." "$payload/" || return 1
    if [ "$kind" = cuda ]; then
        # The separate pinned CUDA redistributable archive can use a different directory layout.
        find "$unpack" \( -type f -o -type l \) \( -name 'libcudart.so*' -o -name 'libcublas.so*' -o -name 'libcublasLt.so*' \) \
            -exec cp -a -t "$payload" -- {} + || return 1
    fi
    [ -x "$payload/ggml-rpc-server" ] || { printf 'ggml-rpc-server missing from package.\n' >&2; return 1; }
    devices=$(LD_LIBRARY_PATH="$payload${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" "$payload/llama-server" --list-devices 2>&1) || {
        printf 'The %s engine could not start. %s\n' "$kind" "$devices" >&2; return 1;
    }
    case "$kind" in
        vulkan) printf '%s\n' "$devices" | grep -Ei '^[[:space:]]*Vulkan[0-9]+:' | grep -Eiv 'llvmpipe|lavapipe|software rasterizer' >/dev/null || return 1 ;;
        cuda) printf '%s\n' "$devices" | grep -Eq '^[[:space:]]*CUDA[0-9]+:' || return 1 ;;
    esac
    printf '%s %s\n' "$tag" "$kind" > "$payload/aicluster-runtime.txt" || return 1
    mv -T -- "$payload" "$target" || return 1
    printf 'Runtime ready at %s (%s %s)\n' "$target" "$tag" "$kind"
}

case "$backend" in
    auto) prepare vulkan || { printf 'Vulkan unavailable. Preparing CPU runtime.\n' >&2; prepare cpu; } ;;
    *) prepare "$backend" ;;
esac
