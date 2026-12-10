#!/bin/sh
set -eu

pairing=
backend=auto
offline=
install_deps=0
while [ "$#" -gt 0 ]; do
    case "$1" in
        --pairing) pairing=${2:?Missing worker pairing file}; shift 2 ;;
        --backend) backend=${2:?Missing backend}; shift 2 ;;
        --runtime-dir) offline=${2:?Missing staged runtime directory}; shift 2 ;;
        --install-deps) install_deps=1; shift ;;
        *) printf 'Usage: sudo sh %s --pairing worker.json [--backend auto|cpu|vulkan|cuda] [--runtime-dir directory] [--install-deps]\n' "$0" >&2; exit 2 ;;
    esac
done
[ "$(id -u)" -eq 0 ] || { printf 'Run this installer as root with sudo.\n' >&2; exit 1; }
[ -n "$pairing" ] && [ -f "$pairing" ] || { printf 'Provide the controller-generated worker pairing file with --pairing.\n' >&2; exit 2; }
case "$backend" in auto|cpu|vulkan|cuda) ;; *) printf 'Unknown backend: %s\n' "$backend" >&2; exit 2 ;; esac
[ "$(uname -sm)" = 'Linux x86_64' ] || { printf 'This installer requires Linux x64.\n' >&2; exit 1; }
command -v systemctl >/dev/null || { printf 'This installer requires systemd.\n' >&2; exit 1; }
script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
IFS= read -r tag < "$script_dir/runtime-assets.tsv"
[ -x "$script_dir/aicluster" ] || { printf 'Extract the installer next to the Linux aicluster executable.\n' >&2; exit 1; }
unit=/etc/systemd/system/aicluster-worker.service
[ ! -e "$unit" ] || { printf 'The worker is already installed. Remove it with uninstall-worker.sh before reinstalling.\n' >&2; exit 1; }

staging=$(mktemp -d)
trap 'rm -rf -- "$staging"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
if [ -z "$offline" ]; then
    marker="$script_dir/runtime/aicluster-runtime.txt"
    if { [ "$backend" = auto ] || [ "$backend" = vulkan ]; } &&
        [ -f "$marker" ] && [ "$(cat -- "$marker")" = "$tag vulkan" ]; then
        offline="$script_dir/runtime"
    else
        if [ "$install_deps" -eq 1 ]; then
            sh "$script_dir/test-runtime.sh" --backend "$backend" --install-deps --deps-only
        fi
        sh "$script_dir/get-runtime.sh" --backend "$backend" --destination "$staging/runtime"
        offline="$staging/runtime"
    fi
fi
[ -x "$offline/llama-server" ] && [ -x "$offline/ggml-rpc-server" ] || {
    printf 'The supplied runtime directory must contain executable llama-server and ggml-rpc-server binaries.\n' >&2; exit 1;
}
set -- --runtime "$offline" --backend "$backend"
if [ "$install_deps" -eq 1 ]; then set -- "$@" --install-deps; fi
sh "$script_dir/test-runtime.sh" "$@"

if ! id aicluster-worker >/dev/null 2>&1; then
    nologin=$(command -v nologin || printf /usr/sbin/nologin)
    useradd --system --user-group --no-create-home --home-dir /var/lib/aicluster --shell "$nologin" aicluster-worker
fi
getent group aicluster-worker >/dev/null || { printf 'Missing dedicated aicluster-worker group.\n' >&2; exit 1; }
for group in video render; do
    if getent group "$group" >/dev/null; then usermod -a -G "$group" aicluster-worker; fi
done

install -d -m 0755 /usr/local/lib/aicluster
install -d -m 0750 -o root -g aicluster-worker /etc/aicluster
install -d -m 0750 -o aicluster-worker -g aicluster-worker /var/lib/aicluster
install -m 0755 "$script_dir/aicluster" /usr/local/lib/aicluster/aicluster

replace_runtime() {
    runtime_source=$1
    runtime_path=$2
    runtime_stage=$(mktemp -d "$(dirname -- "$runtime_path")/.runtime-stage.XXXXXX")
    mkdir -- "$runtime_stage/next"
    if ! cp -a -- "$runtime_source/." "$runtime_stage/next/" ||
        ! chown -hR root:root "$runtime_stage/next" ||
        ! chmod -R a+rX,go-w "$runtime_stage/next"; then
        rm -rf -- "$runtime_stage"
        return 1
    fi
    if [ -e "$runtime_path" ] || [ -L "$runtime_path" ]; then
        mv -T -- "$runtime_path" "$runtime_stage/previous" || {
            rm -rf -- "$runtime_stage"; return 1;
        }
    fi
    if ! mv -T -- "$runtime_stage/next" "$runtime_path"; then
        if [ -e "$runtime_stage/previous" ] || [ -L "$runtime_stage/previous" ]; then
            mv -T -- "$runtime_stage/previous" "$runtime_path" || return 1
        fi
        rm -rf -- "$runtime_stage"
        return 1
    fi
    rm -rf -- "$runtime_stage"
}
replace_runtime "$offline" /usr/local/lib/aicluster/runtime
install -m 0640 -o root -g aicluster-worker -- "$pairing" /etc/aicluster/worker.json
install -m 0644 "$script_dir/aicluster-worker.service" "$unit"
systemctl daemon-reload
if ! systemctl enable --now aicluster-worker.service; then
    journalctl -u aicluster-worker.service -n 25 --no-pager >&2 || true
    printf 'Worker startup failed. Run uninstall-worker.sh before retrying.\n' >&2
    exit 1
fi
printf 'AI Cluster Worker installed. Check it from the controller with aicluster status.\n'
printf 'For a direct LAN connection, allow the pairing file listener port from your private LAN if you use a host firewall.\n'
