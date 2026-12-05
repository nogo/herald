#!/bin/sh
set -eu

# Herald install/update script
# Usage: curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/install.sh | sh
#
# Fresh install: creates user, directories, downloads binary
# Update:        downloads new binary, restarts service if running

REPO="nogo/herald"
INSTALL_DIR="/usr/local/bin"
DATA_DIR="/etc/herald"
DEPLOY_DIR="/opt/deploy"
USER="herald"
GIT_GROUP="herald-git"
UNIT_PATH="/etc/systemd/system/herald.service"
HELPER_DIR="/var/lib/herald"
HELPER_SOCKET="/run/herald/helper.sock"

# --- helpers ---

info() { printf '  \033[36m%s\033[0m\n' "$*"; }
ok()   { printf '  \033[32m✓\033[0m %s\n' "$*"; }
warn() { printf '  \033[33m!\033[0m %s\n' "$*"; }
err()  { printf '  \033[31m✗\033[0m %s\n' "$*" >&2; }
die()  { err "$*"; exit 1; }

need_cmd() {
    command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"
}

# write_service writes the systemd unit and a placeholder environment file, then
# reloads systemd. Idempotent — also called on update so hardening changes
# propagate. ExecStart omits --config so the daemon auto-detects
# $DATA_DIR/repo/config.yml after `herald init` runs. A custom services_dir
# requires editing ReadWritePaths below by hand.
#
# Docker is optional: only compose stacks need it. The Docker lines go into the
# unit only when Docker is installed now; a ReadWritePaths entry for a missing
# socket would stop the unit from starting. Install Docker later and rerun
# this script: the update path rewrites the unit.
write_service() {
    DOCKER_UNIT=""
    DOCKER_REQUIRES=""
    DOCKER_SOCK=""
    if command -v docker >/dev/null 2>&1; then
        DOCKER_UNIT=" docker.service"
        DOCKER_REQUIRES="Requires=docker.service"
        DOCKER_SOCK=" /var/run/docker.sock"
    fi
    cat > "$UNIT_PATH" <<EOF
[Unit]
Description=Herald - deployment daemon
Documentation=https://github.com/${REPO}
After=network-online.target herald-helper.socket${DOCKER_UNIT}
Wants=network-online.target herald-helper.socket${DOCKER_UNIT}
${DOCKER_REQUIRES}

[Service]
Type=simple
User=${USER}
Group=${USER}
ExecStart=${INSTALL_DIR}/herald serve --data-dir ${DATA_DIR}
Restart=on-failure
RestartSec=10
TimeoutStartSec=30
TimeoutStopSec=30

# Environment — secrets go in the environment file, never in the unit file
EnvironmentFile=-${DATA_DIR}/environment

# Security hardening
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=${DATA_DIR} ${DEPLOY_DIR}${DOCKER_SOCK} /home/${USER}
PrivateTmp=true
ProtectHome=read-only
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectKernelLogs=true
ProtectControlGroups=true
ProtectHostname=true
ProtectClock=true
RestrictNamespaces=true
RestrictRealtime=true
RestrictSUIDSGID=true
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
LockPersonality=true
SystemCallArchitectures=native
# Note: docker socket access is root-equivalent; these directives harden the
# herald process surface but do not contain a compromised docker socket.

# Logging
StandardOutput=journal
StandardError=journal
SyslogIdentifier=herald

[Install]
WantedBy=multi-user.target
EOF

    # Placeholder environment file (loaded by the unit; never holds secrets at rest).
    if [ ! -f "$DATA_DIR/environment" ]; then
        cat > "$DATA_DIR/environment" <<'ENVEOF'
# Herald environment variables
# Add environment variables here. They will be loaded by the systemd service.
# Example:
# GITHUB_TOKEN=ghp_xxxxxxxxxxxxxxxxxxxx
ENVEOF
        chown "$USER:$USER" "$DATA_DIR/environment"
        chmod 600 "$DATA_DIR/environment"
    fi

    systemctl daemon-reload
    ok "systemd unit written to $UNIT_PATH"
}

# setup_podman prepares the herald user for `runtime: quadlet` stacks when
# Podman is installed: subordinate uid/gid ranges (useradd -r allocates none,
# and rootless Podman refuses to start without them) and linger, so the user's
# systemd manager, which runs the Quadlet units, starts at boot without a
# login. Idempotent; skipped without Podman.
setup_podman() {
    command -v podman >/dev/null 2>&1 || return 0
    for f in /etc/subuid /etc/subgid; do
        touch "$f"
        if ! grep -q "^${USER}:" "$f"; then
            # Next free range after every existing one, 65536 ids wide.
            start=$(awk -F: 'BEGIN{m=100000} {e=$2+$3; if (e>m) m=e} END{print m}' "$f")
            echo "${USER}:${start}:65536" >> "$f"
        fi
    done
    if command -v loginctl >/dev/null 2>&1; then
        loginctl enable-linger "$USER"
    fi
    # Rootless Caddy (a Quadlet unit when no compose stack exists) binds 80 and
    # 443, below the kernel's default of 1024. Lower the limit to 80, never
    # raise it: a rootless mail server may already rely on a lower value (25).
    if command -v sysctl >/dev/null 2>&1; then
        current=$(sysctl -n net.ipv4.ip_unprivileged_port_start 2>/dev/null || echo 0)
        if [ "$current" -gt 80 ]; then
            echo "net.ipv4.ip_unprivileged_port_start=80" > /etc/sysctl.d/50-herald.conf
            sysctl -q -w net.ipv4.ip_unprivileged_port_start=80
            ok "Unprivileged ports start at 80 (/etc/sysctl.d/50-herald.conf)"
        fi
    fi
    ok "Podman ready for '$USER' (subuid/subgid ranges, linger)"
}

# setup_git_push lets the operator push to the bare server repo as the herald
# user, so its hooks run as herald and never as the operator. The hooks and
# the repo belong to herald; if they ran as the pusher, a compromised herald
# user could edit a hook and run code as the operator, often root, on the
# next push. Idempotent; called on install and on every update.
#
# Each plain key in the operator's authorized_keys may push as herald,
# restricted to git-shell: no shell, no forwarding. Those keys already reach
# herald through the operator's sudo, so this grants nothing new. A key with
# options (from=, expiry-time=, command=) is skipped: copying it would drop
# its limits. Comments, disabled keys among them, are skipped too.
setup_git_push() {
    BARE_REPO="$DATA_DIR/server.git"
    # Earlier releases let other users push by trusting the repo system-wide.
    # A push as anyone but herald would run herald-owned hooks as that user.
    if git config --system --get-all safe.directory 2>/dev/null | grep -qxF "$BARE_REPO"; then
        git config --system --fixed-value --unset-all safe.directory "$BARE_REPO"
        warn "Pushes to $BARE_REPO now go as '$USER': git remote set-url <remote> ssh://$USER@<host>$BARE_REPO"
    fi

    GIT_SHELL=$(command -v git-shell 2>/dev/null || true)
    if [ -z "$GIT_SHELL" ]; then
        warn "git-shell not found — cannot set up pushes as '$USER'"
        return 0
    fi
    OPERATOR_NAME="${SUDO_USER:-root}"
    OPERATOR_HOME=$(getent passwd "$OPERATOR_NAME" | cut -d: -f6)
    SOURCE_KEYS="$OPERATOR_HOME/.ssh/authorized_keys"
    HERALD_HOME=$(getent passwd "$USER" | cut -d: -f6)
    KEYS="$HERALD_HOME/.ssh/authorized_keys"
    install -d -o "$USER" -g "$USER" -m 700 "$HERALD_HOME/.ssh"
    [ -f "$KEYS" ] || install -o "$USER" -g "$USER" -m 600 /dev/null "$KEYS"
    if [ -f "$SOURCE_KEYS" ]; then
        SKIPPED=$(awk '!/^[[:space:]]*(#|$)/ && $1 !~ /^(ssh-|ecdsa-|sk-)/' "$SOURCE_KEYS" | wc -l)
        [ "$SKIPPED" -eq 0 ] || warn "$SKIPPED key(s) with options in $SOURCE_KEYS not copied; add them to $KEYS by hand"
        awk '$1 ~ /^(ssh-|ecdsa-|sk-)/ && NF >= 2 {print $1, $2}' "$SOURCE_KEYS" |
        while read -r type blob; do
            grep -qF "$blob" "$KEYS" && continue
            printf 'restrict,command="%s -c \\"$SSH_ORIGINAL_COMMAND\\"" %s %s %s-push\n' \
                "$GIT_SHELL" "$type" "$blob" "$OPERATOR_NAME" >> "$KEYS"
        done
        ok "Keys of '$OPERATOR_NAME' may push as '$USER' (git-shell only)"
    else
        warn "No $SOURCE_KEYS — add a push key to $KEYS by hand, prefixed with restrict,command=\"$GIT_SHELL -c \\\"\$SSH_ORIGINAL_COMMAND\\\"\""
    fi
    # sshd without PAM refuses a key login for a locked account ('!'); '*'
    # still allows no password login.
    if getent shadow "$USER" | cut -d: -f2 | grep -q '^!'; then
        usermod -p '*' "$USER"
    fi
}

# write_helper_units installs the root helper: a socket the herald user may
# connect to, and the service systemd starts on the first connection. The
# helper holds the secret store and creates each Quadlet stack's own user, so
# it runs as root; its hardening keeps what that work does not need.
# Idempotent; called on install and on every update.
write_helper_units() {
    install -d -o root -g root -m 700 "$HELPER_DIR"
    cat > /etc/systemd/system/herald-helper.socket <<EOF
[Unit]
Description=Herald helper socket
Documentation=https://github.com/${REPO}

[Socket]
ListenStream=${HELPER_SOCKET}
SocketUser=root
SocketGroup=${USER}
SocketMode=0660
DirectoryMode=0755

[Install]
WantedBy=sockets.target
EOF
    cat > /etc/systemd/system/herald-helper.service <<EOF
[Unit]
Description=Herald helper - secrets and stack users (root)
Documentation=https://github.com/${REPO}
Requires=herald-helper.socket
After=herald-helper.socket
# User managers start after systemd-user-sessions.service: the egress
# firewall is back before a lingering stack user starts its containers.
Before=systemd-user-sessions.service

[Service]
Type=simple
ExecStartPre=${INSTALL_DIR}/herald helper restore-egress --helper-dir ${HELPER_DIR}
ExecStart=${INSTALL_DIR}/herald helper serve --helper-dir ${HELPER_DIR} --daemon-user ${USER}
Restart=on-failure
RestartSec=5

# No ProtectKernelModules: nft may need to load nf_tables.
NoNewPrivileges=true
PrivateTmp=true
ProtectKernelTunables=true
ProtectKernelLogs=true
ProtectClock=true
ProtectHostname=true
RestrictRealtime=true
RestrictSUIDSGID=true
LockPersonality=true
SystemCallArchitectures=native
RestrictAddressFamilies=AF_UNIX AF_NETLINK
StandardOutput=journal
StandardError=journal
SyslogIdentifier=herald-helper

# Started at boot, not only on the first connection: it restores the egress
# firewall of Quadlet stacks before their containers reach the network.
[Install]
WantedBy=multi-user.target
EOF
    install -d -o root -g root -m 755 /usr/local/lib/herald /usr/local/lib/herald/native
    systemctl daemon-reload
    systemctl enable --now herald-helper.socket >/dev/null 2>&1 || warn "could not enable herald-helper.socket"
    systemctl enable herald-helper.service >/dev/null 2>&1 || warn "could not enable herald-helper.service"
    # A running helper keeps the old binary until it restarts.
    systemctl try-restart herald-helper.service >/dev/null 2>&1 || true
    ok "Helper ready ($HELPER_SOCKET, store in $HELPER_DIR)"
}

# migrate_store moves a store the herald user still holds into the helper's.
# Nothing is deleted: the old files move into a root-only directory.
migrate_store() {
    if [ -f "$DATA_DIR/secrets.age" ] || [ -f "$DATA_DIR/age.key" ] || [ -f "$DATA_DIR/age.key.cred" ]; then
        "$INSTALL_DIR/herald" helper migrate --data-dir "$DATA_DIR" --helper-dir "$HELPER_DIR" --daemon-user "$USER" ||
            warn "secret migration failed — fix the error above, then: sudo herald helper migrate"
    fi
}

# --- checks ---

if [ "$(id -u)" -ne 0 ]; then
    die "This script must be run as root. Try: sudo sh install.sh"
fi

need_cmd git
# Compose stacks run on Docker, Quadlet stacks on Podman; one of them is enough.
if ! command -v docker >/dev/null 2>&1 && ! command -v podman >/dev/null 2>&1; then
    die "Docker or Podman is required"
fi

# Detect downloader
if command -v curl >/dev/null 2>&1; then
    DL="curl -fsSL -o"
elif command -v wget >/dev/null 2>&1; then
    DL="wget -qO"
else
    die "curl or wget required"
fi

# --- detect mode ---

IS_UPDATE=false
OLD_VERSION=""
if [ -x "$INSTALL_DIR/herald" ]; then
    IS_UPDATE=true
    OLD_VERSION=$("$INSTALL_DIR/herald" version 2>/dev/null || echo "unknown")
    info "Existing installation found: $OLD_VERSION"
fi

# --- detect arch ---

ARCH=$(uname -m)
case "$ARCH" in
    x86_64|amd64)  ARCH="amd64" ;;
    aarch64|arm64) ARCH="arm64" ;;
    *)             die "Unsupported architecture: $ARCH" ;;
esac

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
    linux)  ;;
    darwin) ;;
    *)      die "Unsupported OS: $OS" ;;
esac

# --- download ---

info "Downloading herald for ${OS}/${ARCH}..."

ARCHIVE="herald_${OS}_${ARCH}.tar.gz"
RELEASE_URL="https://github.com/${REPO}/releases/latest/download/${ARCHIVE}"
CHECKSUMS_URL="https://github.com/${REPO}/releases/latest/download/checksums.txt"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

$DL "$TMP/herald.tar.gz" "$RELEASE_URL" || die "Download failed. Check https://github.com/${REPO}/releases"

# Verify the download against the published checksums before trusting it.
if command -v sha256sum >/dev/null 2>&1; then
    SHA_CMD="sha256sum"
elif command -v shasum >/dev/null 2>&1; then
    SHA_CMD="shasum -a 256"
else
    die "sha256sum or shasum is required to verify the download"
fi

$DL "$TMP/checksums.txt" "$CHECKSUMS_URL" || die "Could not download checksums.txt for verification"
EXPECTED=$(grep -F "$ARCHIVE" "$TMP/checksums.txt" | head -1 | awk '{print $1}')
[ -n "$EXPECTED" ] || die "No checksum found for $ARCHIVE in checksums.txt"
ACTUAL=$($SHA_CMD "$TMP/herald.tar.gz" | awk '{print $1}')
if [ "$EXPECTED" != "$ACTUAL" ]; then
    die "Checksum mismatch for $ARCHIVE (expected $EXPECTED, got $ACTUAL) — refusing to install"
fi
ok "Checksum verified"

tar -xzf "$TMP/herald.tar.gz" -C "$TMP"

# Find the binary (GoReleaser puts it inside the archive)
BINARY=$(find "$TMP" -name herald -type f | head -1)
if [ -z "$BINARY" ]; then
    die "herald binary not found in archive"
fi

chmod +x "$BINARY"
NEW_VERSION=$($BINARY version 2>/dev/null || echo "herald")
ok "Downloaded $NEW_VERSION"

# --- update path ---

if [ "$IS_UPDATE" = true ]; then
    # The setup steps run on every update, also with an unchanged binary:
    # rerunning the script is how an operator applies them after installing
    # Podman, or repairs them.
    if [ "$OLD_VERSION" = "$NEW_VERSION" ]; then
        ok "Already up to date ($NEW_VERSION); refreshing setup"
        if command -v systemctl >/dev/null 2>&1; then
            write_service
            write_helper_units
            migrate_store
            info "Unit refreshed; it applies on the next restart: systemctl restart herald"
        fi
        setup_podman
        setup_git_push
        exit 0
    fi

    info "Updating: $OLD_VERSION -> $NEW_VERSION"
    install -m 755 "$BINARY" "$INSTALL_DIR/herald"
    ok "Binary updated"

    # Refresh the unit so hardening/path changes in this release propagate.
    if command -v systemctl >/dev/null 2>&1; then
        write_service
        write_helper_units
        migrate_store
    fi
    setup_podman
    setup_git_push

    # Restart service if running
    if command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet herald 2>/dev/null; then
        info "Restarting herald service..."
        systemctl restart herald
        ok "Service restarted"
    else
        warn "Service not running. Start with: systemctl start herald"
    fi

    cat <<EOF

  ──────────────────────────────────────
  Herald updated: $OLD_VERSION -> $NEW_VERSION
  ──────────────────────────────────────
EOF
    exit 0
fi

# --- fresh install ---

# Create user
if id "$USER" >/dev/null 2>&1; then
    ok "User '$USER' already exists"
else
    info "Creating user '$USER'..."
    if getent group docker >/dev/null 2>&1; then
        useradd -r -m -d "/home/$USER" -s /bin/bash -G docker "$USER"
        ok "User '$USER' created (docker group)"
    else
        useradd -r -m -d "/home/$USER" -s /bin/bash "$USER"
        ok "User '$USER' created"
    fi
fi

# Ensure user is in docker group
if getent group docker >/dev/null 2>&1 && ! id -nG "$USER" | grep -qw docker; then
    usermod -aG docker "$USER"
    ok "Added '$USER' to docker group"
fi

# Group of the data dir. Pushes go over SSH as herald (setup_git_push), so the
# operator needs no membership: a push as any other user would run herald's
# hooks as that user. The setgid bit makes new files under $DATA_DIR inherit
# the group.
getent group "$GIT_GROUP" >/dev/null 2>&1 || groupadd "$GIT_GROUP"
usermod -aG "$GIT_GROUP" "$USER"

# Directories
install -d -o "$USER" -g "$GIT_GROUP" -m 2710 "$DATA_DIR"
install -d -o "$USER" -g "$USER" -m 755 "$DEPLOY_DIR"
ok "Directories ready"

# Install binary
install -m 755 "$BINARY" "$INSTALL_DIR/herald"
ok "Installed to $INSTALL_DIR/herald"

# systemd unit (written disabled/stopped — there is no config until `herald init`)
if command -v systemctl >/dev/null 2>&1; then
    write_service
    write_helper_units
else
    warn "systemd not found — skipping service install"
fi
setup_podman
setup_git_push

cat <<EOF

  ──────────────────────────────────────
  Herald installed: $NEW_VERSION

  Binary:   $INSTALL_DIR/herald
  User:     $USER
  Data:     $DATA_DIR
  Deploy:   $DEPLOY_DIR
  Service:  $UNIT_PATH (installed, not started)

  Next steps:

    # 1. Bootstrap from your server repo (handles auth, secrets, webhooks):
    sudo -iu $USER herald init <your-org/server-repo>

    # ...or, without GitHub, create a bare server repo to \`git push\` to:
    sudo -iu $USER herald init

    # 2. Start the daemon (wires Caddy + webhooks on first start):
    sudo systemctl enable --now herald

  Set any required app secrets with:
    sudo herald secret set <stack>/<key>

  Uninstall later with:
    curl -fsSL https://raw.githubusercontent.com/$REPO/main/scripts/uninstall.sh | sudo sh

  ──────────────────────────────────────
EOF
