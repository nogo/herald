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
[ -x "$binary" ] && [ -f /etc/herald/server ] && [ -f /etc/herald/Caddyfile ] &&
    [ -d "$worker/server.git" ] && [ -f "$system/herald.approvals.socket" ] &&
    [ -f "$override" ] || fail "upgrade requires an existing Herald 6 installation"
exec 9</var/lib/herald
flock -n 9 || fail "another upgrade is running"
runuser -u caddy -- /usr/bin/caddy validate --config /etc/herald/Caddyfile --adapter caddyfile
systemd-analyze verify --man=no "$units"/*.socket "$units"/*.service "$units"/*.path

# Both locks stay held until the command exits. Workers wait on their
# normal journal lock, so incoming decisions and events stay queued.
runuser -u herald -- touch "$worker/lock"
[ -f "$worker/lock" ] && [ ! -L "$worker/lock" ] || fail "invalid worker lock"
exec 8<"$worker/lock"
flock -n 8 || fail "deployment in progress, retry after it finishes"

targets=""
changed=""
restart="herald-helper.service herald.approvals.service"
activate() {
    systemd-tmpfiles --create "$tmpfiles" &&
    systemctl daemon-reload &&
    systemctl restart $restart || return 1
    for service in $restart; do
        systemctl is-active --quiet "$service" || return 1
    done
}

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
        done
        # A failed start may have exhausted systemd's service start limit.
        systemctl reset-failed $restart herald-helper.socket herald.approvals.socket || :
        activate || echo "Files restored. Service recovery failed, check systemctl status." >&2
    fi
    for dest in $targets; do
        rm -f "$dest.herald-old" "$dest.herald-new"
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
    if [ -e "$dest" ]; then ln "$dest" "$dest.herald-old"; fi
    case "$dest" in
        "$override") restart="$restart caddy.service" ;;
        */herald.webhook.socket)
            if systemctl is-active --quiet herald.webhook.socket; then restart="$restart herald.webhook.socket"; fi ;;
        *.socket|*.path) restart="$restart ${dest##*/}" ;;
    esac
}

stage "$1" "$binary" 755
stage "$units/caddy.override" "$override" 644
stage "$units/herald.conf" "$tmpfiles" 644
for file in "$units"/*.service "$units"/*.socket "$units"/*.path; do
    stage "$file" "$system/${file##*/}" 644
done
if [ -z "$targets" ]; then echo "Herald is already up to date."; exit 0; fi
for dest in $targets; do
    changed="$dest $changed"
    mv -fT "$dest.herald-new" "$dest"
done
activate || fail "could not activate the new Herald services"
echo "Herald upgraded."
