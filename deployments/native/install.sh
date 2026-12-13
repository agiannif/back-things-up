#!/usr/bin/env bash
# Installs or upgrades back-things-up on the Pi: the binary, a pinned restic, the systemd
# units, and (first install only) the config, ssh key, and restic password.
#
# From a GitHub release, fetching this script from the same tag it installs:
#   curl -fsSL https://raw.githubusercontent.com/agiannif/back-things-up/<tag>/deployments/native/install.sh | sudo VERSION=<tag> bash
# Without VERSION it installs the latest release.
#
# From local files (what the integration tests do):
#   sudo BINARY=./btu CONFIG_EXAMPLE=deployments/native/config.example.toml \
#       UNIT_DIR=deployments/native RESTIC_BINARY=/path/to/restic bash deployments/native/install.sh
#
# The timers are enabled only once the config names the server and its host key is pinned;
# until then it prints the next steps. It never overwrites the config, key, or password,
# and it never installs system packages: it lists missing prerequisites and stops.
set -euo pipefail

# Upgrading restic = bumping this and re-running install.
RESTIC_VERSION="0.20.0"

GITHUB_REPO="agiannif/back-things-up"
INSTALL_PATH="/usr/local/bin/btu"
RESTIC_DIR="/usr/local/lib/back-things-up"
RESTIC_PATH="$RESTIC_DIR/restic"
CONFIG_DIR="/etc/back-things-up"
CONFIG_FILE="$CONFIG_DIR/config.toml"
KEY_FILE="$CONFIG_DIR/id_ed25519"
KNOWN_HOSTS="$CONFIG_DIR/known_hosts"
PASSWORD_FILE="$CONFIG_DIR/restic-password"
# Root-only: the mirror can hold setuid files from the server.
STATE_DIR="/var/lib/back-things-up"
SYSTEMD_DIR="/etc/systemd/system"
EXAMPLE_HOST="server.example.com"
UNITS=(back-things-up.service back-things-up.timer back-things-up-check.service
    back-things-up-check.timer back-things-up-pull.service)
TIMERS=(back-things-up.timer back-things-up-check.timer)

# ---- prereqs ----------------------------------------------------------------

if [ "$(id -u)" -ne 0 ]; then
    echo "error: must be run as root (use sudo)" >&2
    exit 1
fi

download_release=false
if [ -z "${BINARY:-}" ] || [ -z "${CONFIG_EXAMPLE:-}" ] || [ -z "${UNIT_DIR:-}" ]; then
    download_release=true
fi

required=(rsync ssh ssh-keygen sha256sum)
if [ "$download_release" = true ] || [ -z "${RESTIC_BINARY:-}" ]; then
    required+=(curl)
fi
if [ -z "${RESTIC_BINARY:-}" ]; then
    required+=(bzip2)
fi
missing=()
for cmd in "${required[@]}"; do
    if ! command -v "$cmd" &>/dev/null; then
        missing+=("$cmd")
    fi
done
if [ "${#missing[@]}" -gt 0 ]; then
    echo "error: missing prerequisites: ${missing[*]}" >&2
    echo "install them (e.g. sudo apt install rsync) and re-run" >&2
    exit 1
fi

WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

arch() {
    case "$(dpkg --print-architecture)" in
        amd64 | arm64) dpkg --print-architecture ;;
        *)
            echo "error: unsupported architecture: $(dpkg --print-architecture)" >&2
            exit 1
            ;;
    esac
}

# ---- release download (skipped when local files are given) ------------------

if [ "$download_release" = true ]; then
    if [ -z "${VERSION:-}" ]; then
        echo "Fetching latest release version..."
        VERSION=$(curl -fsSL "https://api.github.com/repos/$GITHUB_REPO/releases/latest" \
            | grep '"tag_name"' \
            | sed 's/.*"tag_name": *"\([^"]*\)".*/\1/')
    fi
    if [ -z "$VERSION" ]; then
        echo "error: could not determine version; set VERSION=<tag> to pin one" >&2
        exit 1
    fi
    release_url="https://github.com/$GITHUB_REPO/releases/download/$VERSION"
    ARCH=$(arch)
    echo "Downloading back-things-up $VERSION ($ARCH)..."
    if [ -z "${BINARY:-}" ]; then
        BINARY="$WORK_DIR/btu"
        curl -fsSL "$release_url/btu_linux_$ARCH" -o "$BINARY"
    fi
    if [ -z "${CONFIG_EXAMPLE:-}" ]; then
        CONFIG_EXAMPLE="$WORK_DIR/config.example.toml"
        curl -fsSL "$release_url/config.example.toml" -o "$CONFIG_EXAMPLE"
    fi
    if [ -z "${UNIT_DIR:-}" ]; then
        UNIT_DIR="$WORK_DIR/units"
        mkdir "$UNIT_DIR"
        for unit in "${UNITS[@]}"; do
            curl -fsSL "$release_url/$unit" -o "$UNIT_DIR/$unit"
        done
    fi
fi

for f in "$BINARY" "$CONFIG_EXAMPLE" "${UNITS[@]/#/$UNIT_DIR/}"; do
    if [ ! -f "$f" ]; then
        echo "error: file not found: $f" >&2
        exit 1
    fi
done

# ---- restic -----------------------------------------------------------------

installed_restic=""
if [ -x "$RESTIC_PATH" ]; then
    installed_restic=$("$RESTIC_PATH" version 2>/dev/null || true)
fi
if [[ "$installed_restic" == "restic $RESTIC_VERSION "* ]]; then
    echo "restic $RESTIC_VERSION already installed"
else
    if [ -z "${RESTIC_BINARY:-}" ]; then
        ARCH=$(arch)
        restic_url="https://github.com/restic/restic/releases/download/v$RESTIC_VERSION"
        restic_file="restic_${RESTIC_VERSION}_linux_${ARCH}.bz2"
        echo "Downloading restic $RESTIC_VERSION ($ARCH)..."
        mkdir "$WORK_DIR/restic"
        curl -fsSL "$restic_url/$restic_file" -o "$WORK_DIR/restic/$restic_file"
        curl -fsSL "$restic_url/SHA256SUMS" -o "$WORK_DIR/restic/SHA256SUMS"
        # The dir holds only the one download, so --ignore-missing checks exactly it.
        (cd "$WORK_DIR/restic" && sha256sum -c --ignore-missing --quiet SHA256SUMS)
        RESTIC_BINARY="$WORK_DIR/restic/restic"
        bunzip2 -c "$WORK_DIR/restic/$restic_file" > "$RESTIC_BINARY"
    fi
    if [ ! -f "$RESTIC_BINARY" ]; then
        echo "error: file not found: $RESTIC_BINARY" >&2
        exit 1
    fi
    install -d -m 0755 "$RESTIC_DIR"
    install -m 0755 "$RESTIC_BINARY" "$RESTIC_PATH"
    echo "Installed restic $RESTIC_VERSION to $RESTIC_PATH"
fi

# ---- binary -----------------------------------------------------------------

install -m 0755 "$BINARY" "$INSTALL_PATH"
echo "Installed $INSTALL_PATH"

# ---- dirs, config, key, and password (first install only) -------------------

install -d -m 0700 "$CONFIG_DIR" "$STATE_DIR"
# The pull unit's InaccessiblePaths and ReadWritePaths must exist, or it fails to start.
install -d -m 0700 "$STATE_DIR/repo" "$STATE_DIR/mirror" "$STATE_DIR/pull" "$STATE_DIR/restore"

if [ ! -f "$CONFIG_FILE" ]; then
    install -m 0600 "$CONFIG_EXAMPLE" "$CONFIG_FILE"
    echo "Wrote example config to $CONFIG_FILE"
fi

if [ ! -f "$KEY_FILE" ]; then
    ssh-keygen -t ed25519 -N "" -C back-things-up -f "$KEY_FILE" >/dev/null
    echo "Generated ssh key $KEY_FILE"
fi

if [ ! -f "$PASSWORD_FILE" ]; then
    (umask 077 && head -c 32 /dev/urandom | base64 > "$PASSWORD_FILE")
    echo "Generated restic password $PASSWORD_FILE"
fi

# ---- systemd units ----------------------------------------------------------

for unit in "${UNITS[@]}"; do
    install -m 0644 "$UNIT_DIR/$unit" "$SYSTEMD_DIR/$unit"
done
systemctl daemon-reload
echo "Installed systemd units"

# ---- enable timers, or explain what's missing -------------------------------

host=$(sed -n 's/^host *= *"\([^"]*\)".*/\1/p' "$CONFIG_FILE" | head -n 1)

echo ""
if [ -n "$host" ] && [ "$host" != "$EXAMPLE_HOST" ] && [ -s "$KNOWN_HOSTS" ]; then
    systemctl --quiet enable --now "${TIMERS[@]}"
    echo "back-things-up is installed and its timers are enabled."
    echo ""
    echo "  Status:    sudo btu status"
    echo "  Back up:   sudo systemctl start back-things-up.service"
    echo "  Timers:    systemctl list-timers 'back-things-up*'"
    exit 0
fi

if [ -z "$host" ] || [ "$host" = "$EXAMPLE_HOST" ]; then
    target="<server>"
else
    target="$host"
fi
tag="${VERSION:-<tag>}"
pubkey=$(cat "$KEY_FILE.pub")

echo "back-things-up is installed; its timers are not enabled yet. Next steps:"
echo ""
echo "  1. On the server, set up the backup user with this Pi's public key:"
echo ""
echo "       $pubkey"
echo ""
echo "     curl -fsSL https://raw.githubusercontent.com/$GITHUB_REPO/$tag/deployments/server/setup.sh \\"
echo "         | sudo VERSION=$tag bash -s -- \"$pubkey\""
echo ""
echo "  2. Pin the server's ssh host key:"
echo ""
echo "       sudo sh -c 'ssh-keyscan -t ed25519 $target > $KNOWN_HOSTS'"
echo "       sudo ssh-keygen -lf $KNOWN_HOSTS"
echo ""
echo "     and check that the fingerprint matches what the server prints for:"
echo ""
echo "       ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub"
echo ""
echo "  3. Set host in $CONFIG_FILE to the server's address."
echo ""
echo "  4. Save the restic password in your password manager. Without it the backups"
echo "     cannot be read:"
echo ""
echo "       sudo cat $PASSWORD_FILE"
echo ""
echo "  5. Re-run this install to enable the timers."
