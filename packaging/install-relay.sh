#!/bin/sh
set -eu

if [ "$#" -ne 2 ] || [ "$1" != --token-file ]; then
    printf 'Usage: sudo sh %s --token-file /path/to/relay.key\n' "$0" >&2
    exit 2
fi
token_file=$2
[ "$(id -u)" -eq 0 ] || { printf 'Run this installer as root with sudo.\n' >&2; exit 1; }
[ "$(uname -sm)" = 'Linux x86_64' ] || { printf 'This installer requires Linux x64.\n' >&2; exit 1; }
if ! command -v systemctl >/dev/null || [ ! -d /run/systemd/system ]; then
    printf 'This installer requires a running systemd system manager.\n' >&2
    exit 1
fi

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
[ -x "$script_dir/aicluster" ] || { printf 'Extract the installer beside the Linux aicluster executable.\n' >&2; exit 1; }
if [ ! -f "$token_file" ] || ! LC_ALL=C awk '
    NR == 1 { sub(/\r$/, ""); valid = length($0) == 64 && $0 ~ /^[0-9a-f]+$/ }
    END { exit !(NR == 1 && valid) }
' < "$token_file"; then
    printf 'Supply a relay key file exported with aicluster relay-key --out relay.key.\n' >&2
    exit 1
fi

account=aicluster-relay
unit=/etc/systemd/system/aicluster-relay.service
app=/usr/local/lib/aicluster-relay
config=/etc/aicluster-relay
for path in "$unit" "$app" "$config"; do
    if [ -e "$path" ] || [ -L "$path" ]; then
        printf 'Relay setup already exists at %s. Inspect the existing installation before reinstalling.\n' "$path" >&2
        exit 1
    fi
done
if id "$account" >/dev/null 2>&1 || getent group "$account" >/dev/null 2>&1; then
    printf 'The dedicated aicluster-relay account or group already exists. Inspect the existing setup.\n' >&2
    exit 1
fi

nologin=$(command -v nologin || printf /usr/sbin/nologin)
useradd --system --user-group --no-create-home --shell "$nologin" "$account"
install -d -m 0755 -o root -g root "$app"
install -d -m 0750 -o root -g "$account" "$config"
install -m 0755 -o root -g root "$script_dir/aicluster" "$app/aicluster"
install -m 0640 -o root -g "$account" -- "$token_file" "$config/relay.key"
install -m 0644 -o root -g root "$script_dir/aicluster-relay.service" "$unit"
systemctl daemon-reload
if ! systemctl enable --now aicluster-relay.service; then
    printf 'Relay startup failed. Check sudo journalctl -u aicluster-relay.service -n 30.\n' >&2
    exit 1
fi
printf 'AI Cluster Relay service installed on 127.0.0.1:7444.\n'
printf 'In your Caddy site for the relay hostname, add: reverse_proxy 127.0.0.1:7444\n'
