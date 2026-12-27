#!/usr/bin/env bash
# geocode-backfill.sh — batch-resolve branches that carry no coordinates.
#
# Drives the server-side geocoding seam (internal/geo/geocode.go →
# POST /api/v1/branches/{id}/geocode), which is enabled by GEOCODE_URL on
# member-svc. The server throttles itself to 1 req/s (Nominatim usage
# policy); this script additionally paces requests.
#
# Env:
#   BASE_URL    member-svc (or gateway) base     (default http://localhost:8096)
#   TENANT_ID   tenant to backfill               (default t1)
#   AUTH_HEADER optional Authorization header    (e.g. "Bearer $TOKEN")
#   THROTTLE_S  seconds between geocode calls    (default 1)
#
# Strategy: read /api/v1/geo/coverage for states with a has_geo gap, list
# branches per state, and geocode the ones whose lat/lng are both zero.
set -euo pipefail

BASE_URL="${BASE_URL:-http://localhost:8096}"
TENANT_ID="${TENANT_ID:-t1}"
THROTTLE_S="${THROTTLE_S:-1}"

hdr=(-H "X-Tenant-ID: ${TENANT_ID}" -H "Content-Type: application/json")
[ -n "${AUTH_HEADER:-}" ] && hdr+=(-H "Authorization: ${AUTH_HEADER}")

echo ">> coverage for tenant ${TENANT_ID} (${BASE_URL})"
coverage=$(curl -fsS "${hdr[@]}" "${BASE_URL}/api/v1/geo/coverage")
echo "$coverage" | python3 -c '
import json, sys
states = json.load(sys.stdin)["states"]
gaps = [s for s in states if s["branches"] > s["has_geo"]]
total = sum(s["branches"] - s["has_geo"] for s in gaps)
print("   %d un-geocoded branches across %d states" % (total, len(gaps)))
for s in gaps:
    print(s["state"])
' > /tmp/geocode-backfill.states
head -1 /tmp/geocode-backfill.states
tail -n +2 /tmp/geocode-backfill.states > /tmp/geocode-backfill.gap-states

attempted=0; resolved=0; failed=0
while IFS= read -r state; do
    [ -z "$state" ] && continue
    branches=$(curl -fsS "${hdr[@]}" "${BASE_URL}/api/v1/branches?state=$(python3 -c "import urllib.parse,sys;print(urllib.parse.quote(sys.argv[1]))" "$state")")
    # ids of branches with zero coordinates
    ids=$(echo "$branches" | python3 -c '
import json, sys
for b in json.load(sys.stdin)["branches"]:
    if not b.get("lat") and not b.get("lng"):
        print(b["id"])
')
    for id in $ids; do
        echo -n ">> geocode ${id} (${state})... "
        attempted=$((attempted + 1))
        if out=$(curl -fsS -X POST "${hdr[@]}" "${BASE_URL}/api/v1/branches/${id}/geocode"); then
            echo "$out" | python3 -c '
import json, sys
r = json.load(sys.stdin)
b = r["branch"]
print("geocoded=%s lat=%s lng=%s" % (r["geocoded"], b.get("lat"), b.get("lng")))'
            case "$out" in
                *'"geocoded":true'*) resolved=$((resolved + 1));;
            esac
        else
            echo "FAILED (geocoder disabled or lookup error)"
            failed=$((failed + 1))
        fi
        sleep "$THROTTLE_S"
    done
done < /tmp/geocode-backfill.gap-states

echo ">> done: ${attempted} attempted, ${resolved} resolved, ${failed} failed"
echo ">> post-backfill coverage:"
curl -fsS "${hdr[@]}" "${BASE_URL}/api/v1/geo/coverage" | python3 -m json.tool
