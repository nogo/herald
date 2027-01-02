#!/bin/sh
# Replace only the executable and the files installed from units/.
set -eu
fail() { echo "$*" >&2; exit 1; }
units=$(dirname "$0")/units
system=/etc/systemd/system
binary=/usr/local/bin/herald
override=$system/caddy.service.d/herald.conf
tmpfiles=/etc/tmpfiles.d/herald.conf
worker=/var/lib/herald-server
[ -x "$binary" ] && [ -f /etc/herald/server ] && [ -d "$worker/server.git" ] ||
    fail "upgrade requires an existing Herald 6 installation"
# This version cannot read the age store of an early Herald 6.
[ ! -e /var/lib/herald/secrets.age ] ||
    fail "save each value with herald secret get, remove /var/lib/herald/secrets.age, upgrade, then set the values again"
exec 9</var/lib/herald
flock -n 9 || fail "another upgrade is running"
restart=herald-helper.service
sockets=herald-helper.socket
conf=herald.conf
if grep -qx 'HERALD_ORIGIN=local' /etc/herald/server; then
    conf=local.conf
    [ -f "$system/herald.drain.path" ] || fail "missing worker"
    systemd-analyze verify --man=no "$units"/herald-helper.* "$units"/herald.drain.*
else
    [ -f /etc/herald/Caddyfile ] && [ -f "$system/herald.approvals.socket" ] && [ -f "$override" ] ||
        fail "missing web approval configuration"
    caddy=$(/usr/bin/caddy version)
    [ "$(printf '%s\n' 2.11 "${caddy#v}" | sort -V | head -n 1)" = 2.11 ] ||
        fail "Caddy 2.11 or newer is required, found ${caddy%% *}. Upgrade Caddy first"
    restart="$restart herald.approvals.service"
    sockets="$sockets herald.approvals.socket"
    runuser -u caddy -- /usr/bin/caddy validate --config /etc/herald/Caddyfile --adapter caddyfile
    systemd-analyze verify --man=no "$units"/*.socket "$units"/*.service "$units"/*.path
fi

# Both locks stay held until the command exits. Workers wait on their
# normal journal lock, so incoming decisions and events stay queued.
runuser -u herald -- touch "$worker/lock"
[ -f "$worker/lock" ] && [ ! -L "$worker/lock" ] || fail "invalid worker lock"
exec 8<"$worker/lock"
flock -n 8 || fail "deployment in progress, retry after it finishes"

targets=""
changed=""
activate() {
    systemd-tmpfiles --create "$tmpfiles" &&
    systemctl daemon-reload &&
    systemctl restart $restart || return 1
    for service in $restart; do
        systemctl is-active --quiet "$service" || return 1
    done
}

# A sync error must not stop a rollback halfway.
sync_dir() { sync "$1" || echo "Could not sync $1, check the disk." >&2; }

finish() {
    status=$?
    trap - EXIT HUP INT TERM
    if [ "$status" != 0 ] && [ -n "$changed" ]; then
        echo "Upgrade failed. Restoring previous files." >&2
        for dest in $changed; do
            if [ -e "$dest.herald-old" ]; then
                if ! [ "$dest.herald-old" -ef "$dest" ]; then
                    mv -fT "$dest.herald-old" "$dest"
                fi
            else
                rm -f "$dest"
            fi
            sync_dir "${dest%/*}"
        done
        # A failed start may have exhausted systemd's service start limit.
        systemctl reset-failed $restart $sockets || :
        activate || echo "Files restored. Service recovery failed, check systemctl status." >&2
    fi
    for dest in $targets; do
        rm -f "$dest.herald-old" "$dest.herald-new"
        sync_dir "${dest%/*}"
    done
    exit "$status"
}
trap finish EXIT
trap 'exit 1' HUP INT TERM

stage() {
    src=$1 dest=$2 mode=$3
    for path in "$dest" "$dest.herald-old" "$dest.herald-new"; do
        [ ! -L "$path" ] || fail "refusing symbolic link $path"
    done
    [ ! -e "$dest.herald-old" ] && [ ! -e "$dest.herald-new" ] || fail "unfinished upgrade at $dest"
    if [ -e "$dest" ]; then
        [ -f "$dest" ] || fail "expected a file at $dest"
        if cmp -s "$src" "$dest" && [ "$(stat -c %u:%g:%a "$dest")" = "0:0:$mode" ]; then return; fi
    fi
    targets="$dest $targets"
    install -m "$mode" "$src" "$dest.herald-new"
    sync "$dest.herald-new"
    if [ -e "$dest" ]; then ln "$dest" "$dest.herald-old"; fi
    sync "${dest%/*}"
    case "$dest" in
        "$override") restart="$restart caddy.service" ;;
        */herald.webhook.socket)
            if systemctl is-active --quiet herald.webhook.socket; then restart="$restart herald.webhook.socket"; fi ;;
        *.socket|*.path) restart="$restart ${dest##*/}" ;;
    esac
}

stage "$1" "$binary" 755
if [ "$conf" != local.conf ]; then stage "$units/caddy.override" "$override" 644; fi
stage "$units/$conf" "$tmpfiles" 644
for file in "$units"/*.service "$units"/*.socket "$units"/*.path; do
    case "$conf:${file##*/}" in
        local.conf:herald.approvals.*|local.conf:herald.webhook*|local.conf:herald.routes.*) continue ;;
    esac
    stage "$file" "$system/${file##*/}" 644
done
if [ -z "$targets" ]; then echo "Herald is already up to date."; exit 0; fi
for dest in $targets; do
    changed="$dest $changed"
    mv -fT "$dest.herald-new" "$dest"
    sync "${dest%/*}"
done
activate || fail "could not activate the new Herald services"
echo "Herald upgraded."
