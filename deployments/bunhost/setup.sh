#!/usr/bin/env bash
# Sets up bunhost so bunpi can pull backups over ssh with one restricted key.
# Safe to re-run: it updates the scripts and replaces the key.
#
# From a tagged release:
#   curl -fsSL https://raw.githubusercontent.com/agiannif/bunhost-backup/<tag>/deployments/bunhost/setup.sh \
#       | sudo VERSION=<tag> bash -s -- "<bunpi public key>"
#
# From local files (what the integration tests do):
#   sudo SCRIPT_DIR=deployments/bunhost bash deployments/bunhost/setup.sh "<bunpi public key>"
#
# It never installs system packages; it lists missing prerequisites and stops.
set -euo pipefail

GITHUB_REPO="agiannif/bunhost-backup"
BACKUP_USER="bunhost-backup"
BACKUP_HOME="/home/$BACKUP_USER"
GATE_PATH="/usr/local/sbin/bunhost-backup-gate"
PREPARE_PATH="/usr/local/sbin/bunhost-backup-prepare"
SUDOERS_FILE="/etc/sudoers.d/bunhost-backup"
STATE_DIR="/var/lib/bunhost-backup"
STAGING_DIR="$STATE_DIR/staging"
# The sudoers rule names rrsync by absolute path, so it has to be exactly here.
RRSYNC="/usr/bin/rrsync"

# ---- prereqs ----------------------------------------------------------------

if [ "$(id -u)" -ne 0 ]; then
    echo "error: must be run as root (use sudo)" >&2
    exit 1
fi

if [ "$#" -ne 1 ]; then
    echo "usage: setup.sh \"<bunpi public key>\"" >&2
    exit 1
fi
PUBKEY="$1"

required=(docker sqlite3 rsync git python3 sudo visudo ssh-keygen)
if [ -z "${SCRIPT_DIR:-}" ]; then
    required+=(curl)
fi
missing=()
for cmd in "${required[@]}"; do
    if ! command -v "$cmd" &>/dev/null; then
        missing+=("$cmd")
    fi
done
if [ ! -x "$RRSYNC" ]; then
    missing+=("rrsync ($RRSYNC)")
fi
if [ "${#missing[@]}" -gt 0 ]; then
    echo "error: missing prerequisites: ${missing[*]}" >&2
    echo "install them (e.g. sudo apt install sqlite3) and re-run" >&2
    exit 1
fi

# ---- public key -------------------------------------------------------------

# The key goes after our forced-command options, so it must be one bare key: a line
# break or leading options would add an authorized_keys entry without the gate.
key_pattern='^(ssh|ecdsa|sk)-[A-Za-z0-9@.-]+ [A-Za-z0-9+/]+=*( [^[:cntrl:]]*)?$'
if [[ "$PUBKEY" == *$'\n'* ]] || ! [[ "$PUBKEY" =~ $key_pattern ]]; then
    echo "error: not a single ssh public key line: $PUBKEY" >&2
    exit 1
fi
if ! ssh-keygen -l -f - <<<"$PUBKEY" >/dev/null 2>&1; then
    echo "error: ssh-keygen does not accept the public key: $PUBKEY" >&2
    exit 1
fi

# ---- scripts (downloaded unless SCRIPT_DIR is given) ------------------------

WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

if [ -z "${SCRIPT_DIR:-}" ]; then
    if [ -z "${VERSION:-}" ]; then
        echo "error: set VERSION=<tag> to download the scripts, or SCRIPT_DIR for local files" >&2
        exit 1
    fi
    SCRIPT_DIR="$WORK_DIR"
    base_url="https://raw.githubusercontent.com/$GITHUB_REPO/$VERSION/deployments/bunhost"
    echo "Downloading bunhost-backup scripts $VERSION..."
    curl -fsSL "$base_url/prepare.sh" -o "$SCRIPT_DIR/prepare.sh"
    curl -fsSL "$base_url/gate.sh" -o "$SCRIPT_DIR/gate.sh"
fi

for f in "$SCRIPT_DIR/prepare.sh" "$SCRIPT_DIR/gate.sh"; do
    if [ ! -f "$f" ]; then
        echo "error: file not found: $f" >&2
        exit 1
    fi
done

install -m 0755 -o root -g root "$SCRIPT_DIR/prepare.sh" "$PREPARE_PATH"
install -m 0755 -o root -g root "$SCRIPT_DIR/gate.sh" "$GATE_PATH"
echo "Installed $PREPARE_PATH and $GATE_PATH"

# ---- system user ------------------------------------------------------------

# sshd runs forced commands through the login shell, so it must be a real shell.
if ! id -u "$BACKUP_USER" &>/dev/null; then
    useradd --system --create-home --home-dir "$BACKUP_HOME" --shell /bin/sh "$BACKUP_USER"
    echo "Created user $BACKUP_USER"
fi
usermod --shell /bin/sh "$BACKUP_USER"
# A '*' password allows no password login but, unlike the '!' useradd sets, does not
# count as locked, which would make sshd refuse key logins too.
usermod --password '*' "$BACKUP_USER"

# ---- sudoers ----------------------------------------------------------------

# prepare takes no arguments ("" forbids them); rrsync's arguments are pinned.
cat > "$WORK_DIR/sudoers" << EOF
# Managed by bunhost-backup setup.sh.
Defaults:$BACKUP_USER env_keep += "SSH_ORIGINAL_COMMAND"
$BACKUP_USER ALL=(root) NOPASSWD: $PREPARE_PATH "", $RRSYNC -ro $STAGING_DIR
EOF
if ! visudo -cqf "$WORK_DIR/sudoers"; then
    echo "error: generated sudoers file is invalid; $SUDOERS_FILE left unchanged" >&2
    exit 1
fi
install -m 0440 -o root -g root "$WORK_DIR/sudoers" "$SUDOERS_FILE"
echo "Wrote $SUDOERS_FILE"

# ---- authorized key ---------------------------------------------------------

# The file holds only our one line, so rewriting it replaces an old key.
install -d -m 0700 -o "$BACKUP_USER" -g "$BACKUP_USER" "$BACKUP_HOME/.ssh"
printf 'command="%s",restrict %s\n' "$GATE_PATH" "$PUBKEY" > "$WORK_DIR/authorized_keys"
install -m 0600 -o "$BACKUP_USER" -g "$BACKUP_USER" "$WORK_DIR/authorized_keys" "$BACKUP_HOME/.ssh/authorized_keys"
echo "Wrote $BACKUP_HOME/.ssh/authorized_keys"

# ---- staging ----------------------------------------------------------------

install -d -m 0755 -o root -g root "$STATE_DIR"
install -d -m 0700 -o root -g root "$STAGING_DIR"

# ---- next step --------------------------------------------------------------

echo ""
echo "bunhost-backup is set up on this host."
echo ""
echo "Next step: on bunpi, pin this host's ssh key:"
echo ""
echo "  ssh-keyscan -t ed25519 <this host> | sudo tee /etc/bunhost-backup/known_hosts"
if [ -f /etc/ssh/ssh_host_ed25519_key.pub ]; then
    echo ""
    echo "and check that its fingerprint matches this host's:"
    echo ""
    echo "  $(ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub)"
fi
