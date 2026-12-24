#!/usr/bin/env bash
# Register (or update) the PFAEngine Postgres source connector with the
# Debezium Connect REST API. Idempotent: uses PUT .../config, so re-running
# applies the same desired state instead of failing with 409.
#
# The connector config is a TEMPLATE (postgres-source.json.tpl) containing
# ${DB_PASSWORD}; this script renders it to a mktemp file (never into the
# repo) so no plaintext database password is committed.
#
# Usage:
#   DB_PASSWORD=secret ./register.sh                  # connect at localhost:8083
#   CONNECT_URL=http://connect:8083 DB_PASSWORD=secret ./register.sh
# (from the host against the compose stack: http://localhost:8183 — see compose port remap)
#   ./register.sh --delete                            # remove the connector
#
# Password resolution order: CONNECTOR_DB_PASSWORD, then POSTGRES_PASSWORD
# (matches the compose service), then the DB_PASSWORD env var itself.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONNECT_URL="${CONNECT_URL:-http://localhost:8183}"
CONNECTOR="pfaengine-postgres-source"
TEMPLATE_FILE="$HERE/postgres-source.json.tpl"

if [[ "${1:-}" == "--delete" ]]; then
  curl -fsS -X DELETE "$CONNECT_URL/connectors/$CONNECTOR" || true
  echo "connector $CONNECTOR deleted (or did not exist)"
  exit 0
fi

DB_PASSWORD="${CONNECTOR_DB_PASSWORD:-${POSTGRES_PASSWORD:-${DB_PASSWORD:-}}}"
if [[ -z "$DB_PASSWORD" ]]; then
  echo "error: database password required — set CONNECTOR_DB_PASSWORD or POSTGRES_PASSWORD" >&2
  exit 1
fi

# Render the template to a temp file outside the repo; never persist the
# rendered connector config (it would contain the plaintext password).
RENDERED="$(mktemp "${TMPDIR:-/tmp}/postgres-source.XXXXXX.json")"
trap 'rm -f "$RENDERED"' EXIT
DB_PASSWORD="$DB_PASSWORD" python3 - "$TEMPLATE_FILE" "$RENDERED" <<'PY'
import json
import os
import sys

tpl_file, out_file = sys.argv[1], sys.argv[2]
with open(tpl_file) as fh:
    tpl = fh.read()
# JSON-escape the password (handles quotes/backslashes safely) and
# substitute it into the template placeholder.
escaped = json.dumps(os.environ["DB_PASSWORD"])[1:-1]
rendered = tpl.replace("${DB_PASSWORD}", escaped)
if "${" in rendered:
    sys.exit("error: unsubstituted ${...} placeholder remains in " + tpl_file)
# Validate the rendered template parses as JSON before touching the API.
json.loads(rendered)
with open(out_file, "w") as fh:
    fh.write(rendered)
PY

# Wait for Connect's REST API (plugin discovery can take a while on boot).
for _ in $(seq 1 30); do
  if curl -fsS "$CONNECT_URL/connectors" >/dev/null 2>&1; then break; fi
  echo "waiting for Connect at $CONNECT_URL ..."
  sleep 5
done

# PUT /connectors/<name>/config wants the bare config object (no "name").
python3 - "$RENDERED" "$CONNECT_URL" "$CONNECTOR" <<'PY'
import json
import sys
import urllib.request

config_file, connect_url, connector = sys.argv[1], sys.argv[2], sys.argv[3]
with open(config_file) as fh:
    payload = json.load(fh)
body = json.dumps(payload["config"]).encode()
req = urllib.request.Request(
    f"{connect_url}/connectors/{connector}/config",
    data=body,
    headers={"Content-Type": "application/json"},
    method="PUT",
)
with urllib.request.urlopen(req, timeout=30) as resp:
    out = json.load(resp)
print(f"PUT {resp.status}: connector {out['name']} registered/updated")
PY

curl -fsS "$CONNECT_URL/connectors/$CONNECTOR/status" | python3 -m json.tool
