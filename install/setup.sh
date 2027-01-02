#!/bin/sh
# Configure only Herald and its dedicated native Caddy frontend.
set -eu
umask 022
fail() { echo "$*" >&2; exit 1; }
[ "$#" -ge 4 ] || fail "expected binary, server ID, approval domain and SSH public key file"
binary=$1
server=$2
domain=$3
key=$4
shift 4
units=$(dirname "$0")/units
docker=no
webhook=no
for arg do
    case "$arg" in
        --with-docker) docker=yes ;;
        --webhook) webhook=yes ;;
        *) fail "unexpected argument $arg" ;;
    esac
done
case "$server$domain" in *[!a-z0-9.-]*) fail "invalid server or domain" ;; esac
printf '%s\n' "$server" | grep -Eq '^[a-z][a-z0-9-]{0,47}$' || fail "invalid server ID"
origin=https://$domain
routes=/var/lib/herald-routes/sites.caddy
if [ "$domain" = --local-approval ]; then
    origin=local
    routes=
    [ "$webhook" = no ] || fail "local approvals have no HTTP receiver"
else
    printf '%s\n' "$domain" | grep -Eq '^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$' || fail "invalid approval domain"
    [ -x /usr/bin/caddy ] && id caddy >/dev/null || fail "install native Caddy first"
    caddy=$(/usr/bin/caddy version)
    [ "$(printf '%s\n' 2.11 "${caddy#v}" | sort -V | head -n 1)" = 2.11 ] ||
        fail "Caddy 2.11 or newer is required, found ${caddy%% *}"
fi
[ -f "$key" ] && [ "$(awk 'END {print NR}' "$key")" = 1 ] || fail "expected one SSH public key"
awk '$1 !~ /^(sk-)?ssh-ed25519(@openssh.com)?$/ || NF<2 {exit 1}' "$key" && ssh-keygen -l -f "$key" >/dev/null || fail "expected an Ed25519 public key"
for command in sync mktemp mv systemctl systemd-tmpfiles git runuser useradd groupadd; do
    command -v "$command" >/dev/null || fail "missing $command"
done
if [ "$docker" = yes ]; then docker compose version >/dev/null || fail "install Docker Compose first"; fi
if [ "$webhook" = yes ]; then
    [ -s /etc/credstore.encrypted/herald-webhook ] || fail "provision the encrypted webhook credential first"
fi
for path in /etc/herald /var/lib/herald /var/lib/herald-server /var/lib/herald-review /etc/systemd/system/herald.service /home/herald /etc/systemd/system/caddy.service.d/herald.conf; do
    [ ! -e "$path" ] || fail "existing $path, use a fresh host"
done
for account in herald hreview hhook; do
    if id "$account" >/dev/null 2>&1; then fail "existing account $account"; fi
done
# Stage beside the destination so publication is a single rename.
publish() (
    dest=$1 mode=$2 src=$3
    shift 3
    tmp=$(mktemp "$dest.herald-new.XXXXXXXX")
    trap 'rm -f "$tmp"' EXIT
    if [ "$src" = - ]; then
        cat > "$tmp"
        chmod "$mode" "$tmp"
    else
        install -m "$mode" "$@" "$src" "$tmp"
    fi
    sync "$tmp"
    mv -fT "$tmp" "$dest"
    sync "${dest%/*}"
)

# From here on a failure leaves a half-configured host.
trap '[ "$?" = 0 ] || echo "Installation failed. Fix the cause and start again from a fresh host." >&2' EXIT
groupadd --system herald-events
useradd --system --user-group --no-create-home --home-dir /home/herald --shell /bin/sh --groups herald-events herald
useradd --system --user-group --no-create-home --shell /usr/sbin/nologin hreview
if [ "$origin" != local ]; then useradd --system --user-group --no-create-home --shell /usr/sbin/nologin hhook; fi
if [ "$docker" = yes ]; then usermod -aG docker herald; fi
install -d -m 755 /etc/herald /usr/local/bin /usr/local/lib/herald/native /home/herald/.ssh
install -d -m 700 /var/lib/herald
install -d -m 700 -o herald -g herald /var/lib/herald-server
install -d -m 700 -o hreview -g hreview /var/lib/herald-review
install -d -m 2750 -o herald -g hreview /var/lib/herald-requests
install -d -m 2770 -o herald -g hreview /var/lib/herald-decisions
if [ "$origin" != local ]; then
    install -d -m 755 /etc/systemd/system/caddy.service.d
    install -d -m 2750 -o herald -g caddy /var/lib/herald-routes
    publish /var/lib/herald-routes/sites.caddy 640 /dev/null -o herald -g caddy
fi
# Persist newly created parent directories before installing the services.
sync /var/lib/ /etc/ /etc/systemd/system/ /home/herald /home/ /usr/local/lib/herald /usr/local/lib/ /usr/local/
if [ "$binary" != /usr/local/bin/herald ]; then publish /usr/local/bin/herald 755 "$binary"; fi
publish /etc/herald/server 644 - <<ENV
HERALD_SERVER=$server
HERALD_ORIGIN=$origin
HERALD_ROUTES=$routes
ENV
if [ "$origin" != local ]; then
publish /etc/herald/Caddyfile 644 - <<CONF
{
    admin unix//run/herald-caddy/admin.sock
}

$domain {
    header Strict-Transport-Security max-age=31536000
    handle /webhook {
        request_body {
            max_size 1MiB
        }
        reverse_proxy unix//run/herald-webhook.sock
    }
    handle {
        reverse_proxy unix//run/herald-approvals.sock
    }
}

import /var/lib/herald-routes/sites.caddy
CONF
fi
publish /usr/local/lib/herald/git-access 755 - <<'GATE'
#!/bin/sh
case "$SSH_ORIGINAL_COMMAND" in
    "git-upload-pack '/var/lib/herald-server/server.git'") exec git-upload-pack /var/lib/herald-server/server.git ;;
    "git-receive-pack '/var/lib/herald-server/server.git'") exec git-receive-pack /var/lib/herald-server/server.git ;;
    *) exit 1 ;;
esac
GATE
authorized=$(awk '{print "restrict,command=\042/usr/local/lib/herald/git-access\042 " $1 " " $2}' "$key")
publish /home/herald/.ssh/authorized_keys 644 - <<KEY
$authorized
KEY
usermod -p '*' herald
for file in "$units"/*.socket "$units"/*.service "$units"/*.path; do
    case "$origin:${file##*/}" in
        local:herald.approvals.*|local:herald.webhook*|local:herald.routes.*) continue ;;
    esac
    publish "/etc/systemd/system/${file##*/}" 644 "$file"
done
conf=herald.conf
if [ "$origin" = local ]; then conf=local.conf; fi
publish /etc/tmpfiles.d/herald.conf 644 "$units/$conf"
systemd-tmpfiles --create /etc/tmpfiles.d/herald.conf
runuser -u herald -- /usr/local/bin/herald init
if [ "$origin" != local ]; then
    runuser -u caddy -- /usr/bin/caddy validate --config /etc/herald/Caddyfile --adapter caddyfile
    publish /etc/systemd/system/caddy.service.d/herald.conf 644 "$units/caddy.override"
fi
systemctl daemon-reload
systemctl enable --now herald-helper.socket herald.drain.path
systemctl enable herald-helper.service
if [ "$origin" != local ]; then
    systemctl enable --now herald.approvals.socket herald.routes.path
    systemctl enable caddy.service
    if [ "$webhook" = yes ]; then systemctl enable --now herald.webhook.socket; fi
    systemctl restart caddy.service
fi
# SSH policy belongs to the host. Point out a policy that would refuse the key.
if policy=$(sshd -T -C user=herald,host=localhost,addr=127.0.0.1 2>/dev/null); then
    printf '%s\n' "$policy" | grep -Eq '^authorizedkeysfile .*\.ssh/authorized_keys' ||
        echo "Warning: sshd does not read /home/herald/.ssh/authorized_keys. See docs/config.md, SSH access." >&2
    if printf '%s\n' "$policy" | grep -q '^allowusers ' && ! printf '%s\n' "$policy" | grep -q '^allowusers herald$'; then
        echo "Warning: AllowUsers in sshd_config does not name herald. See docs/config.md, SSH access." >&2
    fi
fi
if [ "$origin" = local ]; then
    echo "Herald is ready. Push your infrastructure, then run sudo herald to see what needs you."
    exit 0
fi
echo "Herald is ready. Create your passkey now."
runuser -u hreview -- /usr/local/bin/herald enroll
