#!/bin/sh
set -eu
if [ -e /var/lib/herald-server ]; then
    echo "This uninstaller only supports Herald 5." >&2
    exit 1
fi

# Herald uninstall script
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/uninstall.sh | sudo sh
#   curl -fsSL .../uninstall.sh | sudo sh -s -- --purge        # also delete data + user
#   curl -fsSL .../uninstall.sh | sudo sh -s -- --purge --yes  # skip confirmation
#
# Default: removes the systemd service and binary. Data, secrets, and config under
# /etc/herald and deployed stacks under /opt/deploy are PRESERVED.
# --purge: also removes the herald user, /etc/herald, /opt/deploy and
# /var/lib/herald (the helper's store, incl. the age key), /etc/containers/systemd/herald
# (the Quadlet stacks' units) and /var/lib/herald-stacks (5.0's stack user homes). Quadlet and
# native stacks are stopped first. The stack
# users (herald-<stack>), Podman's volumes and secrets stay; remove them with userdel and podman.

INSTALL_DIR="/usr/local/bin"
DATA_DIR="/etc/herald"
DEPLOY_DIR="/opt/deploy"
USER="herald"
UNIT_PATH="/etc/systemd/system/herald.service"
HELPER_DIR="/var/lib/herald"
QUADLET_DIR="/etc/containers/systemd/herald"

info() { printf '  \033[36m%s\033[0m\n' "$*"; }
ok()   { printf '  \033[32m✓\033[0m %s\n' "$*"; }
warn() { printf '  \033[33m!\033[0m %s\n' "$*"; }
die()  { printf '  \033[31m✗\033[0m %s\n' "$*" >&2; exit 1; }

# --- args ---

PURGE=false
ASSUME_YES=false
for arg in "$@"; do
    case "$arg" in
        --purge)   PURGE=true ;;
        --yes|-y)  ASSUME_YES=true ;;
        *)         die "Unknown argument: $arg (valid: --purge, --yes)" ;;
    esac
done

if [ "$(id -u)" -ne 0 ]; then
    die "This script must be run as root. Try: curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/uninstall.sh | sudo sh"
fi

# --- confirm purge up front, before removing anything ---

if [ "$PURGE" = true ] && [ "$ASSUME_YES" != true ]; then
    printf '\n'
    warn "--purge will permanently DELETE:"
    printf '      %s\n' "$UNIT_PATH       (systemd unit)"
    printf '      %s\n' "$INSTALL_DIR/herald    (binary)"
    printf '      %s\n' "$DATA_DIR              (age key + secrets — UNRECOVERABLE, config, webhook state)"
    printf '      %s\n' "$HELPER_DIR         (helper's age key + secrets — UNRECOVERABLE)"
    printf '      %s\n' "$QUADLET_DIR (Quadlet stacks' units; the stacks stop)"
    printf '      %s\n' "/etc/systemd/system/herald-<stack>.service (native stacks; they stop)"
    printf '      %s\n' "$DEPLOY_DIR            (all deployed stack directories)"
    id "$USER" >/dev/null 2>&1 && printf '      %s\n' "system user '$USER'"
    printf '\n'
    warn "The age key cannot be recovered — encrypted secrets become permanently unreadable."
    printf '  Continue? [y/N] '
    if [ -e /dev/tty ]; then
        read confirm < /dev/tty || confirm=""
    else
        die "No terminal available to confirm. Re-run with: --purge --yes"
    fi
    case "$confirm" in
        y|Y|yes|YES) ;;
        *) die "Aborted. Nothing was removed." ;;
    esac
fi

# --- stop the stacks that run without Docker (only with --purge) ---

# Before anything else: a Quadlet stack must not outlive its egress firewall, and a
# native one needs the herald binary to start.
if [ "$PURGE" = true ] && command -v systemctl >/dev/null 2>&1; then
    for f in "$QUADLET_DIR"/*/*.container; do
        [ -e "$f" ] || continue
        service="$(basename "$f" .container).service"
        systemctl stop "$service" || die "Could not stop $service. Nothing was removed."
        ok "Stopped $service"
    done
    for f in /etc/systemd/system/herald-*.service; do
        [ -e "$f" ] || continue
        head -n 1 "$f" | grep -q '^# Written by the herald helper for native stack ' || continue
        service="$(basename "$f")"
        systemctl disable --now "$service" || die "Could not stop $service. Its data is untouched."
        rm -f "$f"
        ok "Stopped and removed $service"
    done
fi

# --- stop and remove the service ---

if command -v systemctl >/dev/null 2>&1; then
    systemctl disable --now herald 2>/dev/null || true
    ok "Service stopped and disabled"
fi

if command -v systemctl >/dev/null 2>&1; then
    systemctl disable --now herald-helper.socket herald-helper.service 2>/dev/null || true
fi
rm -f /etc/systemd/system/herald-helper.socket /etc/systemd/system/herald-helper.service

if [ -f "$UNIT_PATH" ]; then
    rm -f "$UNIT_PATH"
    command -v systemctl >/dev/null 2>&1 && systemctl daemon-reload || true
    ok "Removed $UNIT_PATH"
fi

# --- remove the binary ---

if [ -x "$INSTALL_DIR/herald" ]; then
    rm -f "$INSTALL_DIR/herald"
    ok "Removed $INSTALL_DIR/herald"
fi

# --- purge data + user (only with --purge) ---

if [ "$PURGE" = true ]; then
    rm -rf "$DATA_DIR" "$DEPLOY_DIR" "$HELPER_DIR" /var/lib/herald-stacks /usr/local/lib/herald "$QUADLET_DIR"
    ok "Removed $DATA_DIR, $HELPER_DIR, /usr/local/lib/herald and $DEPLOY_DIR"
    if command -v nft >/dev/null 2>&1; then
        nft delete table inet herald_egress 2>/dev/null || true
    fi
    # Releases before pushes as herald trusted the bare repo system-wide.
    if command -v git >/dev/null 2>&1; then
        git config --system --fixed-value --unset-all safe.directory "$DATA_DIR/server.git" 2>/dev/null || true
    fi
    # The helper caps each Quadlet stack's slice with a drop-in (5.0 capped
    # the stack user's slice). A drop-in outlives its stack, so a later stack
    # or user of the same name or uid would inherit the cap.
    rm -rf /etc/systemd/system.control/herald-*.slice.d
    getent passwd | awk -F: '$1 ~ /^herald-/ {print $3}' | while read -r uid; do
        rm -rf "/etc/systemd/system.control/user-$uid.slice.d"
    done
    systemctl daemon-reload 2>/dev/null || true
    if id "$USER" >/dev/null 2>&1; then
        userdel "$USER" 2>/dev/null || true
        ok "Removed user '$USER'"
    fi
else
    info "Preserved: $DATA_DIR (age key, secrets, config) and $DEPLOY_DIR (stacks)"
    if [ -d "$QUADLET_DIR" ]; then
        info "Quadlet stacks run on. After a reboot they do not start: nothing restores their egress firewall."
    fi
    info "To remove everything: curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/uninstall.sh | sudo sh -s -- --purge"
fi

# --- Docker leftovers (this script never touches Docker) ---

if command -v docker >/dev/null 2>&1; then
    printf '\n'
    info "Docker containers/volumes for herald stacks are NOT removed by this script."
    info "List them:    docker compose ls --all | grep '^herald-'"
    info "Remove one:   docker compose -p herald-<name> down --volumes"
fi

cat <<EOF

  ──────────────────────────────────────
  Herald uninstalled.
  ──────────────────────────────────────
EOF
