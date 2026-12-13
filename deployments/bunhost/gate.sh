#!/usr/bin/env bash
# Forced command for the bunhost-backup ssh key (installed as
# /usr/local/sbin/bunhost-backup-gate by setup.sh). sshd runs it for every login with
# that key and puts the client's requested command in SSH_ORIGINAL_COMMAND.
#
# Allows exactly two things:
#   prepare                         rebuild the staging dir (sudo, as root)
#   rsync --server --sender ...     read-only pull of the staging dir (sudo rrsync)
# Everything else is refused. Matching is deliberately narrow; rrsync re-reads
# SSH_ORIGINAL_COMMAND and does the real validation of the rsync arguments.
set -euo pipefail

STAGING_DIR="/var/lib/bunhost-backup/staging"

cmd="${SSH_ORIGINAL_COMMAND:-}"

refuse() {
    echo "bunhost-backup-gate: refused: $cmd" >&2
    exit 1
}

case "$cmd" in
    *$'\n'* | *$'\r'*)
        refuse
        ;;
    prepare)
        exec sudo /usr/local/sbin/bunhost-backup-prepare
        ;;
    "rsync --server --sender "*)
        exec sudo /usr/bin/rrsync -ro "$STAGING_DIR"
        ;;
    *)
        refuse
        ;;
esac
