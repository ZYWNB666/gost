#!/usr/bin/env bash
# Run once on the GOST host. Copy only gost-ca.crt into engine images.
set -euo pipefail

if (( $# > 1 )); then
    printf 'Usage: bash %s [certificate-directory]\n' "$0" >&2
    exit 2
fi

ca_directory=${1:-/etc/gost/certs}
ca_certificate="$ca_directory/gost-ca.crt"
ca_private_key="$ca_directory/gost-ca.key"

for ca_file in "$ca_certificate" "$ca_private_key"; do
    if [[ -e "$ca_file" || -L "$ca_file" ]]; then
        printf 'Refusing to replace existing CA file: %s\n' "$ca_file" >&2
        exit 1
    fi
done

umask 077
mkdir -p -- "$ca_directory"
ca_staging=$(mktemp -d "$ca_directory/.ca-new.XXXXXX")
trap 'rm -rf -- "$ca_staging"' EXIT

openssl req -x509 -newkey rsa:3072 -sha256 -nodes -batch \
    -keyout "$ca_staging/gost-ca.key" \
    -out "$ca_staging/gost-ca.crt" \
    -days 3650 \
    -subj '/CN=GOST Image Cache CA' \
    -addext 'basicConstraints=critical,CA:TRUE,pathlen:0' \
    -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -addext 'subjectKeyIdentifier=hash'

openssl verify -CAfile "$ca_staging/gost-ca.crt" "$ca_staging/gost-ca.crt"
chmod 600 "$ca_staging/gost-ca.key"
chmod 644 "$ca_staging/gost-ca.crt"

# Hard links publish complete files without overwriting an existing CA, even
# if two invocations race. Both files are on the destination filesystem.
ln -- "$ca_staging/gost-ca.key" "$ca_private_key"
ln -- "$ca_staging/gost-ca.crt" "$ca_certificate"

printf 'Created CA certificate: %s\nPrivate key (GOST only): %s\n' "$ca_certificate" "$ca_private_key"
openssl x509 -in "$ca_certificate" -noout -subject -dates -fingerprint -sha256
