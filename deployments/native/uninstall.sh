#!/usr/bin/env bash
# Removes bunhost-backup from bunpi: the timers, units, binary, and restic.
#
#   sudo bash uninstall.sh            keeps the config, key, restic password, and repository
#   sudo bash uninstall.sh --purge    also deletes them, and with them the backups
set -euo pipefail

INSTALL_PATH="/usr/local/bin/bunhost-backup"
RESTIC_DIR="/usr/local/lib/bunhost-backup"
CONFIG_DIR="/etc/bunhost-backup"
STATE_DIR="/var/lib/bunhost-backup"
SYSTEMD_DIR="/etc/systemd/system"
# Timers first, so none starts a service once it is stopped.
UNITS=(bunhost-backup.timer bunhost-backup-check.timer bunhost-backup.service
    bunhost-backup-check.service bunhost-backup-pull.service)

if [ "$(id -u)" -ne 0 ]; then
    echo "error: must be run as root (use sudo)" >&2
    exit 1
fi

purge=false
case "${1:-}" in
    "") ;;
    --purge) purge=true ;;
    *)
        echo "usage: uninstall.sh [--purge]" >&2
        exit 1
        ;;
esac

for unit in "${UNITS[@]}"; do
    if systemctl is-active --quiet "$unit" 2>/dev/null; then
        echo "Stopping $unit..."
        systemctl stop "$unit"
    fi
    if systemctl is-enabled --quiet "$unit" 2>/dev/null; then
        systemctl --quiet disable "$unit"
    fi
done

removed_unit=false
for unit in "${UNITS[@]}"; do
    if [ -f "$SYSTEMD_DIR/$unit" ]; then
        rm "$SYSTEMD_DIR/$unit"
        removed_unit=true
    fi
done
if [ "$removed_unit" = true ]; then
    systemctl daemon-reload
    echo "Removed systemd units"
fi

if [ -f "$INSTALL_PATH" ]; then
    rm "$INSTALL_PATH"
    echo "Removed $INSTALL_PATH"
fi
if [ -d "$RESTIC_DIR" ]; then
    rm -rf "$RESTIC_DIR"
    echo "Removed $RESTIC_DIR"
fi

if [ "$purge" = true ]; then
    for dir in "$CONFIG_DIR" "$STATE_DIR"; do
        if [ -d "$dir" ]; then
            rm -rf "$dir"
            echo "Removed $dir"
        fi
    done
fi

echo ""
echo "bunhost-backup has been uninstalled."
if [ "$purge" = false ] && { [ -d "$CONFIG_DIR" ] || [ -d "$STATE_DIR" ]; }; then
    echo ""
    echo "Kept $CONFIG_DIR and $STATE_DIR: the restic repository, its password, the ssh"
    echo "key, and the config. Re-run with --purge to delete them and the backups."
fi
