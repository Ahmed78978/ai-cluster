#!/bin/sh
set -eu
[ "$(id -u)" -eq 0 ] || { printf 'Run this uninstaller as root with sudo.\n' >&2; exit 1; }
unit=/etc/systemd/system/aicluster-worker.service
if [ -f "$unit" ]; then
    systemctl disable --now aicluster-worker.service
    rm -f -- "$unit"
    systemctl daemon-reload
fi
rm -f -- /etc/aicluster/worker.json
rm -rf -- /usr/local/lib/aicluster
printf 'AI Cluster Worker uninstalled. Cached models are retained in /var/lib/aicluster.\n'
