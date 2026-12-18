#!/usr/bin/env bash
# Creates private certificates for PostgreSQL and Redis once. The CA key is discarded,
# so nothing else can ever be signed by it. To replace them, delete the tls-* volumes.
set -euo pipefail
current(){ [[ -s /ca/ca.crt && -s "/tls/$1/tls.key" ]] && [[ "$(openssl x509 -in "/tls/$1/tls.crt" -noout -checkhost "cufs-$1")" == *"does match"* ]]; }
if current postgres && current redis; then exit 0; fi
work="$(mktemp -d)"; trap 'rm -rf "$work"' EXIT
openssl req -x509 -newkey rsa:3072 -nodes -days 3650 -subj "/CN=cufs-internal-ca" \
 -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" -keyout "$work/ca.key" -out "$work/ca.crt" 2>/dev/null
for name in postgres redis; do
 openssl req -newkey rsa:3072 -nodes -subj "/CN=cufs-$name" -keyout "$work/$name.key" -out "$work/$name.csr" 2>/dev/null
 printf 'subjectAltName=DNS:cufs-%s\nextendedKeyUsage=serverAuth\n' "$name" > "$work/ext"
 openssl x509 -req -in "$work/$name.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" -CAcreateserial -days 3649 -extfile "$work/ext" -out "$work/$name.crt" 2>/dev/null
 # Both official images run their server as user 999.
 install -o 999 -g 999 -m 0444 "$work/$name.crt" "/tls/$name/tls.crt"
 install -o 999 -g 999 -m 0400 "$work/$name.key" "/tls/$name/tls.key"
done
install -m 0444 "$work/ca.crt" /ca/ca.crt
