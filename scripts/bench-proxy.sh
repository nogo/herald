#!/bin/sh
# Compare reverse proxies at the job Caddy does for Herald: HTTPS in front of
# one local app. Run it before you replace Caddy or judge a new version.
#
#   scripts/bench-proxy.sh [caddy|nginx|ferron|rpxy|kamal ...]
#
# Needs rootless Podman and openssl. Takes about a minute for all five. The
# default CPU sets need 22 cores. The images stay in the local Podman store.
set -eu
umask 022
proxy_cpus=${PROXY_CPUS:-2,3}
app_cpus=${APP_CPUS:-8-13}
load_cpus=${LOAD_CPUS:-16-21}
[ "$#" -gt 0 ] || set -- caddy nginx ferron rpxy kamal

pod=herald-bench-$$
dir=$(mktemp -d)
chmod 755 "$dir"
trap 'podman pod rm -f -t 1 "$pod" >/dev/null 2>&1 || :; rm -rf "$dir"' EXIT
trap 'exit 1' HUP INT TERM

cd "$dir"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout key.pem -out cert.pem \
    -days 2 -subj /CN=web.example.com -addext subjectAltName=DNS:web.example.com 2>/dev/null
chmod 644 key.pem
head -c 2000 /dev/zero | tr '\0' x > payload

cat > app.cfg <<'CONF'
global
    nbthread 6
defaults
    mode http
    timeout connect 5s
    timeout client 60s
    timeout server 60s
frontend app
    bind 127.0.0.1:9000
    http-request return status 200 content-type text/plain file /b/payload
CONF
cat > Caddyfile <<'CONF'
{
    admin off
    auto_https off
}
https://web.example.com:8443 {
    tls /b/cert.pem /b/key.pem
    reverse_proxy 127.0.0.1:9000
}
CONF
cat > nginx.conf <<'CONF'
worker_processes 2;
events { worker_connections 4096; }
http {
    access_log off;
    upstream app { server 127.0.0.1:9000; keepalive 64; }
    server {
        listen 8443 ssl;
        http2 on;
        server_name web.example.com;
        ssl_certificate /b/cert.pem;
        ssl_certificate_key /b/key.pem;
        location / {
            proxy_pass http://app;
            proxy_http_version 1.1;
            proxy_set_header Connection "";
            proxy_set_header Host $host;
        }
    }
}
CONF
cat > ferron.kdl <<'CONF'
web.example.com:8443 {
    tls "/b/cert.pem" "/b/key.pem"
    proxy "http://127.0.0.1:9000"
}
CONF
cat > rpxy.toml <<'CONF'
listen_port = 8080
listen_port_tls = 8443
[apps.web]
server_name = 'web.example.com'
reverse_proxy = [{ upstream = [{ location = '127.0.0.1:9000' }] }]
tls = { https_redirection = false, tls_cert_path = '/b/cert.pem', tls_cert_key_path = '/b/key.pem' }
CONF

run() {
    name=$1 cpus=$2
    shift 2
    podman run -q -d --pod "$pod" --name "$pod-$name" --cpuset-cpus "$cpus" -v "$dir:/b:ro" "$@" >/dev/null
}

start() {
    case "$1" in
        caddy) run proxy "$proxy_cpus" docker.io/library/caddy:2.11.9-alpine \
            caddy run --config /b/Caddyfile --adapter caddyfile ;;
        nginx) run proxy "$proxy_cpus" docker.io/library/nginx:1.30-alpine nginx -g 'daemon off;' -c /b/nginx.conf ;;
        ferron) run proxy "$proxy_cpus" docker.io/ferronserver/ferron:2 /usr/sbin/ferron -c /b/ferron.kdl ;;
        rpxy) run proxy "$proxy_cpus" -e RUST_LOG=error --entrypoint /rpxy/bin/rpxy docker.io/jqtype/rpxy:latest \
            --config /b/rpxy.toml ;;
        kamal)
            run proxy "$proxy_cpus" docker.io/basecamp/kamal-proxy:latest \
                kamal-proxy run --http-port 8080 --https-port 8443
            sleep 1
            podman exec "$pod-proxy" kamal-proxy deploy web --target 127.0.0.1:9000 --host web.example.com \
                --tls --tls-certificate-path /b/cert.pem --tls-private-key-path /b/key.pem >/dev/null 2>&1 ;;
        *) echo "unknown proxy $1" >&2; return 1 ;;
    esac
}

# Pss divides shared pages between all processes that map them. The number is
# only right while no second container runs from the same image. That is why
# the proxies run one at a time and the app uses an image of its own.
memory() {
    pids=$(podman top "$pod-proxy" hpid | tail -n +2 | tr '\n' ' ')
    podman unshare sh -c 'for pid do cat "/proc/$pid/smaps_rollup"; done' sh $pids |
        awk '/^Pss:/ {kb += $2} END {printf "%.0f MB", kb / 1024}'
}

podman pod create --name "$pod" --add-host web.example.com:127.0.0.1 >/dev/null
run app "$app_cpus" docker.io/library/haproxy:3.4-alpine haproxy -f /b/app.cfg
run load "$load_cpus" docker.io/library/alpine:3.22 sleep 900
podman exec "$pod-load" apk add -q curl wrk

url=https://web.example.com:8443/
printf '%-8s %8s %8s %10s %9s %9s\n' proxy idle loaded requests/s median p99
for proxy do
    start "$proxy"
    tries=0
    until [ "$(podman exec "$pod-load" curl -sk -m 2 -o /dev/null -w '%{http_code}' "$url" || :)" = 200 ]; do
        tries=$((tries + 1))
        if [ "$tries" = 20 ]; then
            echo "$proxy does not answer" >&2
            podman logs --tail 5 "$pod-proxy" >&2
            exit 1
        fi
        sleep 0.25
    done
    idle=$(memory)
    for round in 1 2; do
        podman exec "$pod-load" wrk -t6 -c100 -d4s --latency "$url" > result &
        load=$!
        sleep 3
        loaded=$(memory)
        wait "$load"
        if grep -E 'Non-2xx|Socket errors' result >&2; then exit 1; fi
        awk -v proxy="$proxy" -v idle="$idle" -v loaded="$loaded" '
            / 50%/ {median = $2} / 99%/ {p99 = $2} /^Requests\/sec/ {rate = $2}
            END {printf "%-8s %8s %8s %10.0f %9s %9s\n", proxy, idle, loaded, rate, median, p99}' result
    done
    podman rm -f -t 1 "$pod-proxy" >/dev/null 2>&1
done
