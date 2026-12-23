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
write_service() {
    DOCKER_UNIT=""
    DOCKER_REQUIRES=""
    DOCKER_SOCK=""
    if [ "$DOCKER" = yes ]; then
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
ExecStart=${INSTALL_DIR}/herald serve --data-dir ${DATA_DIR}${HTTP_FLAG}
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

    # Only create the optional environment file on first install.
    if [ "$IS_UPDATE" = false ] && [ ! -e "$DATA_DIR/environment" ]; then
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

# quadlet_proxy reports whether config.yml picks the rootless Quadlet Caddy.
quadlet_proxy() {
    grep -Eqs "^[[:space:]]+proxy:[[:space:]]*[\"']?quadlet" "$DATA_DIR/repo/config.yml"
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
    # Only the rootless Caddy of server.proxy: quadlet needs this: it binds 80 and
    # 443, below the kernel's default of 1024. Lower the limit to 80, never
    # raise it: a rootless mail server may already rely on a lower value (25).
    if quadlet_proxy && command -v sysctl >/dev/null 2>&1; then
        current=$(sysctl -n net.ipv4.ip_unprivileged_port_start 2>/dev/null || echo 0)
        if [ "$current" -gt 80 ]; then
            echo "net.ipv4.ip_unprivileged_port_start=80" > /etc/sysctl.d/50-herald.conf
            sysctl -q -w net.ipv4.ip_unprivileged_port_start=80
            ok "Unprivileged ports start at 80 (/etc/sysctl.d/50-herald.conf)"
        fi
    fi
    ok "Podman ready for '$USER' (subuid/subgid ranges, linger)"
}

# Restrict the key to one repository. Never evaluate client input as a command.
setup_git_push() {
    cat > /usr/local/lib/herald/git-access <<'GATE'
#!/bin/sh
case "$SSH_ORIGINAL_COMMAND" in
    "git-upload-pack '/etc/herald/server.git'") exec git-upload-pack /etc/herald/server.git ;;
    "git-receive-pack '/etc/herald/server.git'") exec git-receive-pack /etc/herald/server.git ;;
    *) echo "Only fetch and push to /etc/herald/server.git are allowed" >&2; exit 1 ;;
esac
GATE
    chmod 755 /usr/local/lib/herald/git-access
    install -d -m 755 -o root -g root /home/herald/.ssh
    printf 'restrict,command="/usr/local/lib/herald/git-access" %s\n' "$PUBLIC_KEY" > /home/herald/.ssh/authorized_keys
    chmod 644 /home/herald/.ssh/authorized_keys
    # Permit public keys on hosts without PAM. '*' cannot match a password.
    usermod -p '*' "$USER"
    ok "One SSH key authorized for /etc/herald/server.git"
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
# No RestrictSUIDSGID: podman unpacks images here, and most hold setuid files.
NoNewPrivileges=true
PrivateTmp=true
ProtectKernelTunables=true
ProtectKernelLogs=true
ProtectClock=true
ProtectHostname=true
RestrictRealtime=true
LockPersonality=true
SystemCallArchitectures=native
# AF_INET and AF_INET6: podman pulls a stack's images as a child of the helper.
RestrictAddressFamilies=AF_UNIX AF_NETLINK AF_INET AF_INET6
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
    systemctl enable --now herald-helper.socket
    systemctl enable herald-helper.service
    # A running helper keeps the old binary until it restarts.
    systemctl try-restart herald-helper.service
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

usage() {
    cat <<'HELP'
Usage: sh install.sh [--yes] [--mode local|github|ssh] [--ssh-key FILE]
                     [--with-docker] [--http] [--install-podman]
Fresh installs default to local configuration and Podman. SSH requires a
single public key file and existing sshd. GitHub requires the HTTP listener.
--install-podman permits apt to install missing Podman. --yes accepts the
displayed plan without a terminal. Updates preserve existing access.
HELP
}

MODE=""
KEY_FILE=""
DOCKER=no
HTTP_FLAG=" --no-http"
APT=no
YES=no
while [ "$#" -gt 0 ]; do
    case "$1" in
        --help|-h) usage; exit 0 ;;
        --mode) MODE=${2:?missing mode}; shift ;;
        --ssh-key) KEY_FILE=${2:?missing public key file}; shift ;;
        --with-docker) DOCKER=yes ;;
        --http) HTTP_FLAG="" ;;
        --install-podman) APT=yes ;;
        --yes) YES=yes ;;
        *) die "Unknown option: $1 (see --help)" ;;
    esac
    shift
done
[ "$(id -u)" -eq 0 ] || die "Run as root: sudo sh install.sh"
need_cmd git
need_cmd systemctl

# stdin may still carry the script from curl.
ask() {
    printf '  %s ' "$1" >&3
    IFS= read -r answer <&3 || die "No answer. Nothing changed."
}
confirm() {
    ask "$1 [y/N]"
    case "$answer" in y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
}
if [ "$YES" = no ]; then
    ( : < /dev/tty ) 2>/dev/null || die "No terminal. Review --help and use --yes for unattended setup."
    exec 3<>/dev/tty
fi

# Detect downloader
if command -v curl >/dev/null 2>&1; then
    DL="curl -fsSL -o"
elif command -v wget >/dev/null 2>&1; then
    DL="wget -qO"
else
    die "curl or wget required"
fi

IS_UPDATE=false
OLD_VERSION=""
PODMAN=no
command -v podman >/dev/null 2>&1 && PODMAN=yes
info "Herald setup on $(uname -srm)"
info "Podman: $PODMAN. Docker CLI: $(command -v docker || echo absent). SSH daemon: $(command -v sshd || echo not-found)."
if [ -x "$INSTALL_DIR/herald" ]; then
    IS_UPDATE=true
    OLD_VERSION=$("$INSTALL_DIR/herald" version 2>/dev/null || echo "unknown")
    [ -z "$MODE$KEY_FILE" ] && [ -n "$HTTP_FLAG" ] && [ "$DOCKER$APT" = nono ] || die "Updates preserve setup. Use only --yes."
    id "$USER" >/dev/null 2>&1 || die "Existing binary but no herald account. Check the installation."
    if id -nG "$USER" | grep -qw docker; then DOCKER=yes; fi
    [ -r "$UNIT_PATH" ] || die "Missing Herald unit. Cannot determine existing HTTP access."
    if ! grep -Eq '^ExecStart=.*[[:space:]]--no-http([[:space:]]|$)' "$UNIT_PATH"; then HTTP_FLAG=""; fi
    info "Remove any obsolete system-wide Git trust for $DATA_DIR/server.git."
    info "Update $OLD_VERSION. Preserve SSH keys and Docker membership. Restart active services and migrate any old secret store."
    warn "Older installs may have copied SSH keys. Review ~herald/.ssh/authorized_keys separately."
else
    if id "$USER" >/dev/null 2>&1 || [ -e /home/herald ] || [ -L /home/herald ]; then
        die "Existing herald account or home. Refusing to replace existing access."
    fi
    if [ "$YES" = no ]; then
        if [ -z "$MODE" ]; then
            ask "Manage configuration via 1) SSH Git push, 2) GitHub, 3) local files [3]?"
            case "$answer" in 1) MODE=ssh ;; 2) MODE=github ;; 3|'') MODE=local ;; *) die "Invalid choice" ;; esac
        fi
        if [ "$DOCKER" = no ] && command -v docker >/dev/null 2>&1; then
            confirm "Grant Docker access for Compose? This grants root-equivalent access and all stack secrets." && DOCKER=yes
        fi
        if [ "$MODE" != github ] && [ -n "$HTTP_FLAG" ]; then
            confirm "Enable HTTP for webhooks and public status? Defaults to all interfaces on port 9483." && HTTP_FLAG=""
        fi
    fi
    MODE=${MODE:-local}
    case "$MODE" in
        ssh)
            need_cmd sshd
            need_cmd ssh-keygen
            need_cmd runuser
            info "Use existing SSH. One deployment key may read and change the server repo. No shell, forwarding, sshd or firewall changes."
            if [ -z "$KEY_FILE" ] && [ "$YES" = no ]; then ask "Path to a public key on this server:"; KEY_FILE=$answer; fi
            [ -f "$KEY_FILE" ] || die "SSH mode requires --ssh-key FILE"
            PUBLIC_KEY=$(awk 'NR!=1 || $1 !~ /^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521)|sk-ssh-ed25519@openssh.com|sk-ecdsa-sha2-nistp256@openssh.com)$/ || $2 !~ /^[A-Za-z0-9+\/=]+$/ {exit 1} {print $1, $2}' "$KEY_FILE") || die "Expected one plain SSH public key"
            fingerprint=$(printf '%s\n' "$PUBLIC_KEY" | ssh-keygen -lf -) || die "Invalid public key"
            info "Deployment key: $fingerprint"
            ;;
        github) HTTP_FLAG="" ;;
        local) ;;
        *) die "Choose --mode ssh, github or local" ;;
    esac
    [ "$MODE" = ssh ] || [ -z "$KEY_FILE" ] || die "--ssh-key requires --mode ssh"
    if [ "$APT" = yes ]; then need_cmd apt-get; fi
    if [ "$DOCKER" = yes ]; then
        need_cmd docker
        getent group docker >/dev/null || die "Docker group missing"
    elif [ "$PODMAN" = no ]; then
        need_cmd apt-get
        if [ "$APT" = no ] && [ "$YES" = no ]; then
            confirm "Install Podman and dependencies via apt?" && APT=yes
        fi
        [ "$APT" = yes ] || die "Install Podman first or pass --install-podman"
    fi
    info "Create herald account, /etc/herald and /opt/deploy. Configuration: $MODE. Install Podman via apt: $APT."
    if [ "$DOCKER" = no ]; then info "Use server.proxy: quadlet for domains, and run this installer again after you push it. Compose requires Docker access."; fi
    if [ "$MODE" = ssh ]; then
        info "Initialize Git and start Herald at boot. SSH key only for /etc/herald/server.git."
    else
        info "Leave SSH unchanged and Herald stopped until configured."
    fi
fi
info "Download latest Herald, check SHA-256, install in $INSTALL_DIR. Enable root helper for secrets, firewall and stack users."
info "Docker group: $DOCKER (membership grants root-equivalent access and all stack secrets)."
if [ -n "$HTTP_FLAG" ]; then info "Daemon HTTP disabled. Local control socket only."
else info "Daemon HTTP enabled for webhooks and status. Default bind is all interfaces on port 9483."; fi
if [ "$PODMAN" = yes ] || [ "$APT" = yes ]; then
    info "Podman: assign subordinate IDs and enable linger for Caddy."
    if quadlet_proxy; then info "server.proxy is quadlet: allow ALL users to bind ports 80 and above if currently restricted."; fi
fi
if [ "$YES" = no ]; then confirm "Apply this plan?" || die "Cancelled. Nothing changed."; fi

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

if [ -n "$HTTP_FLAG" ]; then
    "$BINARY" serve --help | grep -q -- '--no-http' || die "Release lacks --no-http. Refusing to enable HTTP."
fi
if [ "$APT" = yes ] && [ "$PODMAN" = no ]; then
    apt-get update
    apt-get install -y podman
fi
if [ "$IS_UPDATE" = false ]; then
    # The daemon needs writable application directories, never a writable
    # parent of authorized_keys.
    useradd -r -U -M -d /home/herald -s /bin/bash "$USER"
    install -d -o root -g root -m 755 /home/herald
    for dir in .local .config .cache .docker; do
        install -d -o herald -g herald -m 700 "/home/herald/$dir"
    done
    if [ "$DOCKER" = yes ]; then usermod -aG docker "$USER"; fi
    getent group "$GIT_GROUP" >/dev/null 2>&1 || groupadd "$GIT_GROUP"
    usermod -aG "$GIT_GROUP" "$USER"
    install -d -o "$USER" -g "$GIT_GROUP" -m 2710 "$DATA_DIR"
    install -d -o "$USER" -g "$USER" -m 755 "$DEPLOY_DIR"
    ok "Account and directories ready"
fi

install -m 755 "$BINARY" "$INSTALL_DIR/herald"
write_service
write_helper_units
setup_podman

if [ "$IS_UPDATE" = true ]; then
    migrate_store
    # Retire the old system-wide trust exception for daemon-owned hooks.
    if git config --system --get-all safe.directory 2>/dev/null | grep -qxF "$DATA_DIR/server.git"; then
        git config --system --fixed-value --unset-all safe.directory "$DATA_DIR/server.git"
    fi
    systemctl try-restart herald
elif [ "$MODE" = ssh ]; then
    [ -S "$HELPER_SOCKET" ] || die "Root helper socket unavailable"
    runuser -u herald -- "$INSTALL_DIR/herald" init
    systemctl enable --now herald
    setup_git_push
elif [ "$MODE" = github ]; then
    info "Next: sudo -iu herald herald init <owner/repo>"
    info "Then: sudo systemctl enable --now herald"
else
    install -d -o herald -g herald -m 750 "$DATA_DIR/repo"
    info "Next: place config.yml in $DATA_DIR/repo/ readable by herald. Start with sudo systemctl enable --now herald"
fi
ok "$NEW_VERSION installed. Review access with sudo herald permissions."
