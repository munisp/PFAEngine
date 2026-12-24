#!/usr/bin/env bash
# gen-dev-certs.sh — mint a self-signed dev TLS cert+key for the PFAEngine
# api-gateway (and any other httpsrv-based service).
#
# Output (gitignored — never commit real or dev private keys):
#   deploy/dev-certs/dev-cert.pem   server certificate (PEM)
#   deploy/dev-certs/dev-key.pem    PKCS#8 private key (PEM, mode 0600)
#
# SANs: localhost, *.localhost, host.docker.internal, gateway, 127.0.0.1
# Validity: 825 days (the maximum lifetime widely accepted by browsers /
# Apple platforms for self-signed certs).
#
# Dev only. Production uses cert-manager (Let's Encrypt) per docs/TLS.md.
# Usage: scripts/gen-dev-certs.sh [output-dir]
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
OUT_DIR=${1:-"$ROOT/deploy/dev-certs"}
CERT="$OUT_DIR/dev-cert.pem"
KEY="$OUT_DIR/dev-key.pem"
DAYS=825

mkdir -p "$OUT_DIR"

if ! command -v openssl >/dev/null 2>&1; then
    echo "gen-dev-certs: openssl not found in PATH" >&2
    exit 1
fi

# Overwrite guard: rotate explicitly by deleting the old pair first.
if [ -f "$CERT" ] || [ -f "$KEY" ]; then
    echo "gen-dev-certs: $CERT or $KEY already exists — delete to rotate" >&2
    exit 1
fi

openssl req -x509 -newkey rsa:2048 -sha256 -days "$DAYS" -nodes \
    -keyout "$KEY" -out "$CERT" \
    -subj "/CN=localhost/O=PFAEngine dev (self-signed)" \
    -addext "subjectAltName=DNS:localhost,DNS:*.localhost,DNS:host.docker.internal,DNS:gateway,IP:127.0.0.1" \
    2>/dev/null

# Best-effort permissions: some mounts (FUSE, Windows shares) ignore mode
# bits — warn instead of failing so the cert is still usable there.
chmod 600 "$KEY" 2>/dev/null || echo "gen-dev-certs: WARNING: could not chmod 600 $KEY — restrict it manually" >&2
chmod 644 "$CERT" 2>/dev/null || true

# Verify the freshly minted pair actually parses and matches.
openssl x509 -in "$CERT" -noout -subject -dates >/dev/null
CERT_MOD=$(openssl x509 -in "$CERT" -noout -modulus | openssl md5)
KEY_MOD=$(openssl rsa -in "$KEY" -noout -modulus 2>/dev/null | openssl md5)
if [ "$CERT_MOD" != "$KEY_MOD" ]; then
    echo "gen-dev-certs: cert/key mismatch" >&2
    exit 1
fi

echo "gen-dev-certs: wrote $CERT and $KEY (valid $DAYS days)"
openssl x509 -in "$CERT" -noout -subject -dates -ext subjectAltName
echo
echo "Point the gateway at them:"
echo "  TLS_CERT_FILE=$CERT"
echo "  TLS_KEY_FILE=$KEY"
