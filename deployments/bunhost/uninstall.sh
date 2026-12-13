#!/usr/bin/env bash
# Removes everything setup.sh created on bunhost: the bunhost-backup user and its home,
# the sudoers rule, the gate and prepare scripts, and /var/lib/bunhost-backup.
#
#   sudo bash uninstall.sh
set -euo pipefail

BACKUP_USER="bunhost-backup"
BACKUP_HOME="/home/$BACKUP_USER"
SUDOERS_FILE="/etc/sudoers.d/bunhost-backup"
GATE_PATH="/usr/local/sbin/bunhost-backup-gate"
PREPARE_PATH="/usr/local/sbin/bunhost-backup-prepare"
STATE_DIR="/var/lib/bunhost-backup"

if [ "$(id -u)" -ne 0 ]; then
    echo "error: must be run as root (use sudo)" >&2
    exit 1
fi

# ---- access (first, so the key stops working before anything else goes) -----

rm -f "$SUDOERS_FILE"
if id -u "$BACKUP_USER" &>/dev/null; then
    # userdel --remove would also warn about the mail spool a system user never had.
    userdel "$BACKUP_USER"
    rm -rf "$BACKUP_HOME"
    echo "Removed user $BACKUP_USER and $BACKUP_HOME"
fi

# ---- files ------------------------------------------------------------------

rm -f "$GATE_PATH" "$PREPARE_PATH"
rm -rf "$STATE_DIR"

echo "bunhost-backup is removed from this host."
