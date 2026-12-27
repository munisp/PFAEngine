# Geospatial capability

Status: **implemented (v1)** — PostGIS storage + spatial SQL, Apache Sedona
lakehouse analytics spec, staff map view.

## "Geolibre" — interpretation note

The request asked for "geolibre" map visualization. No product by that exact
name exists in the platform's dependency set; we interpret it as the
**libre/open-source mapping stack**: [MapLibre GL](https://maplibre.org)
(the open fork of Mapbox GL) rendering **OpenStreetMap** tiles. Because
`maplibre-gl` is not yet a dependency of `apps/staff-portal`, the v1 view
(`apps/staff-portal/src/views/BranchMap.tsx`) renders a self-contained SVG
schematic of Nigeria with live data from the geo API — no new build
dependency. Upgrading to real tiles is a drop-in: `npm i maplibre-gl`,
render a `maplibregl.Map` with an OSM raster style, and reuse the view's
existing fetchers/marker model.

## Pre-change state (honest assessment)

- `internal/branch.Branch` already carried `Lat`/`Lng float64` fields, but
  they were **never read by any query** — no spatial logic existed anywhere.
- Zero spatial indexes, zero distance calculations, no PostGIS extension.
- The fraud engine had `Tx.StateCode` (string) for same-state heuristics,
  but nothing coordinate-based.
- The lakehouse (`analytics/`) had no spatial zone or job.

## Post-change capabilities

### 1. PostGIS storage + spatial SQL
- `db/migrations/0010_postgis.sql` — `CREATE EXTENSION IF NOT EXISTS postgis`,
  generic `geo_point(kind, tenant_id, entity_id, geog geography(Point,4326),
  updated_at)` table with a GiST index (powers the `<->` KNN operator).
  Because `analytics/extract_full.py` enumerates migrations, `geo_point`
  automatically lands in `lake/bronze/geo_point/` for analytics.
- `internal/geo` — `geo.New(branchEngine, db)`:
  - `Nearest(tenant, lat, lng, k)` — PostGIS KNN
    (`ORDER BY geog <-> ST_SetSRID(ST_MakePoint(lng,lat),4326)::geography`,
    `ST_Distance` for km) when a database is configured; **in-memory
    haversine** over the branch registry otherwise (and as an automatic
    fallback if PostGIS is unavailable). `k<=0 → 5`, capped at 50.
    Un-geocoded branches are excluded.
  - `CoverageByState(tenant)` — branches per state + geocoded count.
  - `UpsertBranchGeo(tenant, branch)` — write-through upsert into
    `geo_point` inside `store.DB.WithTenant`; nil-safe no-op without a DB.
- Validation: impossible coordinates (`|lat|>90`, `|lng|>180`, NaN/Inf) are
  **hard-rejected** (400 VALIDATION). Points outside the Nigeria bounding
  box (lat 4..14, lng 2..15) are **soft-flagged** only (`X-Geo-Outside-
  Nigeria: 1` response header) — diaspora members legitimately query from
  abroad.

### 2. HTTP surface (member-svc)
- `GET /api/v1/geo/branches/nearest?lat=&lng=&k=` → `200 []BranchDistance`
  (`{branch, distance_km}`, ascending). Audit: `GEO_NEAREST`.
- `GET /api/v1/geo/coverage` → `200 {"states": []StateCoverage}`.
  Audit: `GEO_COVERAGE`.
- Branch adds write through to PostGIS via `deps.geoUpsertBranch` (wired
  into `branchAdd`; errors are advisory and never fail the request).

### 3. Apache Sedona lakehouse analytics (spec)
- `analytics/geo/sedona_job.py` — Spark + Sedona batch job: reads bronze
  `member` and `geo_point` parquet, spatial-joins against
  `analytics/geo/ng_states.geo.json` (**simplified** octagonal placeholder
  polygons around state capitals — replace with GADM/NGA-OSM boundaries for
  production), computes per-state member density and a `coverage_gap_score`,
  writes `lake/gold/geo_coverage/dt=YYYY-MM-DD/`. Import-guarded so
  `python3 -m py_compile` passes without Spark; `--selftest` validates the
  GeoJSON (37 features) with no Spark dependency.
- Requirements: `pip install apache-sedona pyspark==3.5.* pyarrow` (JVM
  required; Sedona jars resolved from Maven via `spark.jars.packages`).

### 4. Staff map view
- `apps/staff-portal/src/views/BranchMap.tsx` — SVG schematic Nigeria map
  (lat/lng projected), branch markers, click-to-query nearest branches with
  distances, per-state coverage table with gap highlighting. No new
  dependencies; self-contained fetchers (`api.ts` untouched).

## Production roadmap

1. ~~**Geocoding**~~ — **DONE (Wave 29)**: Nominatim-compatible client in
   `internal/geo/geocode.go` (GEOCODE_URL), wired into branch add and the
   explicit backfill endpoint + `scripts/geocode-backfill.sh` (see
   "Geocoding seam" below). Remaining: self-host Nominatim for volume.
2. ~~**Routing**~~ — **DONE (Wave 29)**: OSRM/BRouter-compatible client in
   `internal/geo/routing.go` (ROUTING_URL) re-scores nearest-branch
   distances with road distances, with `distance_source` provenance on the
   API (see "Routing seam" below). Remaining: self-host OSRM/BRouter with
   an NG extract; add drive-time (duration) to the response.
3. **Member home-branch assignment** — nearest-branch at onboarding from the
   member's verified address; feeds book-a-visit defaults.
4. **Fraud geo-velocity** — extend `fraud.Tx.StateCode` string checks with
   coordinate pairs: flag transactions whose implied speed between
   consecutive locations exceeds physical possibility.
5. ~~**Real boundaries + tiles**~~ — **DONE (Wave 29)**. GADM 4.1 level-1
   polygons now ship as `analytics/geo/ng_states.geo.json` (see §6 below)
   and the staff map renders real MapLibre/OSM tiles with a WebGL fallback
   (see §7 below). Remaining: a **self-hosted tile server** (Martin or
   pg_tileserv directly off PostGIS `geo_point`, or tileserver-gl/switch2osm
   raster) so the portal does not depend on the public OSM tile CDN in
   production; optionally code-split the maplibre chunk out of the main
   staff-portal bundle (build warns the JS chunk exceeds 500 kB).
6. **Sedona at scale** — the job now runs live end-to-end (see §5 below);
   remaining: schedule `sedona_job.py` daily after bronze extraction
   (orchestrator wiring + alerting on row-count drift), and add employer
   and agent layers to `geo_point` (`kind IN ('employer','agent')`) so the
   gold coverage table spans all field-force point types.

## Testing

- `go test ./internal/geo/` — haversine sanity (Lagos Island → Ikeja ≈ 18 km),
  ordering, k default/cap, un-geocoded exclusion, tenant isolation, coverage
  counts, coordinate validation. PostGIS round-trip test runs when
  `TEST_DATABASE_URL` is set (skips cleanly otherwise, including when the
  extension can't be created).
- `python3 -m py_compile analytics/geo/sedona_job.py` and
  `python3 analytics/geo/sedona_job.py --selftest`.
- `tsc -b` + `oxlint` on the staff portal.

## Wave 29 Track D — live execution evidence

### 5. Sedona live evidence (first real run — was import-guarded spec only)

`sedona_job.py` had never been executed before this wave; making it run
surfaced and fixed four real bugs (all in `analytics/geo/sedona_job.py`):

1. Sedona's `geojson` reader parses a FeatureCollection document as ONE
   row (`{type, name, metadata, features}`) — the spec's direct
   `properties.state_code` select could never resolve. Fixed by exploding
   `features` when present (line-delimited feature files still work).
2. `--lake` was accepted but ignored: `bronze_glob`/`gold_out` closed over
   the module-level `LAKE` default, so runs against any non-default lake
   read an empty path. Fixed to thread the `lake` argument through.
3. `geog` parsing assumed raw WKB bytes only; psycopg2 returns PostGIS
   `geography` as hex EWKB **text**. Now normalises binary WKB / hex WKB
   text / WKT.
4. Added `--states` (polygon override, used for the placeholder-vs-GADM
   comparison below) and `SEDONA_JARS` (comma-separated local jars for
   offline/sandboxed environments without Maven access).

**Fixture lake** (hand-built, no Postgres needed):
`analytics/geo/build_fixture_lake.py --lake /tmp/lake-fixture --dt 2025-01-31 --seed 42`
writes bronze parquet via pyarrow exactly as `extract_full.py` would —
441 `member` rows (10 states; some rows carry coordinates only, some a
declared `state_code` only, one London point outside Nigeria) and 12
`geo_point` rows (11 `kind='branch'` WKB points + 1 `kind='agent'` to prove
the kind filter). Members are rejection-sampled INSIDE the real GADM
polygons with shapely, so expected per-state counts are known by
construction; the expected map is written next to the lake
(`geo_fixture_expected.json`).

**Environment / transcript summary** (full logs retained in the wave
report): OpenJDK 17.0.20, Python 3.12.12, pyspark 3.5.10 (Spark 3.5.10),
apache-sedona 1.9.1 with jars `sedona-spark-shaded-3.5_2.12-1.9.1.jar` +
`geotools-wrapper-1.9.1-33.5.jar` (fetched from Maven Central, passed via
`SEDONA_JARS`). Command:
`python3 analytics/geo/sedona_job.py --lake /tmp/lake-fixture --master local[2] --dt 2025-01-31`
→ `lake/gold/geo_coverage/dt=2025-01-31/part-*.parquet`, 37 gold rows,
~11.3 s wall on `local[2]` (sandbox, tiny partitions), zero Spark errors.

**Independent verification (duckdb, not Spark):**
- Real-boundary run: total members 440 = 441 − 1 London point correctly
  outside every polygon; branches 11 = all `kind='branch'` rows (agent row
  excluded); per-state `members`/`branches`/`geocoded_branches` match the
  fixture's expected map exactly (0 mismatches across 37 rows); the 27
  member-less states score `coverage_gap_score = 0.0`.
- `--selftest` passes against the GADM file (37 features, 37 distinct
  state codes).

### 6. GADM level-1 boundaries — adoption, verification, attribution

`analytics/geo/ng_states.geo.json` is now **real GADM 4.1 level-1
administrative boundaries** (downloaded from
`https://geodata.ucdavis.edu/gadm/gadm4.1/json/gadm41_NGA_1.json`, kept
MultiPolygon, EPSG:4326). Verified: **37 features** (36 states + FCT), one
per state, mapped to the platform's 2-letter `state_code` set via an
explicit `NAME_1` table — GADM `ISO_1` was NOT trusted because it differs
for Kebbi (`NG-KE`→`KB`), Kogi (`NG-KO`→`KG`), Nasarawa (`NG-NA`→`NS`) and
is absent for FCT. `analytics/geo/fetch_gadm_ng_states.py` regenerates the
file and fails loudly on any upstream rename.

**Attribution (licence-required):** "Data from GADM (https://gadm.org),
version 4.1." The GADM licence permits academic and other non-commercial
use; **redistribution or commercial use requires prior written permission**
(https://gadm.org/license.html). PFAEngine is a commercial platform, so
this adoption is marked as a licence caveat: before go-live, either obtain
GADM's commercial permission or swap the file for an unencumbered source
(GRID3 Nigeria, Nigeria NBS/ONS boundaries, or OSM admin boundaries via
`admin_level=...`). The job and file schema are source-agnostic; swapping
is a drop-in.

**Placeholder vs real — honest deltas** (same fixture lake, same seed;
placeholder octagons run via `--states` into `dt=2025-01-30`, GADM into
`dt=2025-01-31`, compared with duckdb):

- Members assigned to a state: **337 → 440** of 440 coordinate-carrying
  members (the uniform ~1.1° octagons left 103 members outside every
  polygon, and 34 declared-only members were assigned in both runs).
- Branches: **12 → 11** — the overlapping octagons double-assigned the
  Port Harcourt branch to BOTH Rivers and Abia; real disjoint polygons
  assign it once (Rivers).
- Largest per-state corrections (placeholder → real): Lagos 110 → 152,
  Kano 29 → 60, Oyo 9 → 31, FCT 56 → 76, Kaduna 10 → 24, Borno 2 → 15,
  Plateau 4 → 13; phantom states zeroed: Abia 19 → 0, Jigawa 15 → 0,
  Bayelsa 10 → 0, Imo 9 → 0. Sum of |Δmembers| across the 37 states: 227.
- `area_km2` changed from a meaningless uniform ~10.4 k km² per state to
  real areas (Lagos 3.8 k, Borno 71.7 k km²), which materially re-ranks
  `member_density_per_1000km2` and the gap score.

### 7. MapLibre staff map upgrade + WebGL fallback

`apps/staff-portal` now depends on `maplibre-gl ^6.23.1` (bundled types;
the old `@types/maplibre-gl` targets v1.x and was deliberately NOT used).
`src/views/BranchMap.tsx` renders `src/map/RealMap.tsx`: a real
`maplibregl.Map` over an OSM raster style (`src/map/osmStyle.ts` — single
self-host seam; Martin/pg_tileserv/tileserver-gl notes inline and in
roadmap §5), Nigeria-centred, `NavigationControl`, ranked branch markers
with popup name/city/state/distance, click-to-query nearest (reuses the
existing `/api/v1/geo/branches/nearest` + `/api/v1/geo/coverage` fetchers),
a red query pin, and the per-state coverage panel retained below the map.
Markers are seeded on load with a centroid query so the map never opens
empty.

**Graceful degradation:** `src/map/webgl.ts` probes for WebGL; when
unavailable (old devices, locked-down browsers, some VMs) the view renders
the ORIGINAL SVG schematic (retained in `BranchMap.tsx`, same fetchers and
click behaviour) with an explicit notice — no crash, no blank panel.

**Gates** (run in a /tmp copy per workspace noexec; Node v20.20.2,
maplibre-gl mocked in jsdom tests):
- `node node_modules/typescript/bin/tsc --noEmit -p tsconfig.app.json` — clean.
- `node node_modules/vitest/vitest.mjs run` — **19/19 green** across 3
  files (pre-existing `ui.test.ts` 9, new `map/map.test.ts` 4, new
  `views/BranchMap.test.tsx` 6 covering MapLibre construction, marker
  popups, click-to-query, both fallback modes, coverage panel).
- `node_modules/oxlint/bin/oxlint src` — 0 warnings, 0 errors.
- `node node_modules/vite/bin/vite.js build` — succeeds; bundle
  `dist/assets/index-*.js` 1,344.79 kB min / 364.70 kB gzip,
  `index-*.css` 79.56 kB / 12.45 kB gzip (maplibre dominates; code-split
  deferred to roadmap §5).

---

## Wave 29 Track C — PostGIS live on the rootless PG15 (Item 1)

PostGIS had never actually run before this wave: the rootless PG15 tarball
(`/tmp/pgsys`, Debian 12 bookworm userland) shipped no extension binaries, so
`CREATE EXTENSION postgis` always failed and every PostGIS code path was
haversine-only in practice. Resolved by rehydrating the distro packages:

- `apt-get download` (user-level apt state; `deb.debian.org` bookworm) of
  `postgresql-15-postgis-3` + `postgresql-15-postgis-3-scripts` (3.3.2+dfsg-1)
  and the runtime chain (`libgeos-c1v5` + `libgeos3.11.1`, `libproj25`,
  `libgdal32`, `libprotobuf-c1`, `libjson-c5`, `libsfcgal1`), `dpkg-deb -x`
  into an extract dir, `.so` files into
  `$PGSYS/usr/lib/postgresql/15/lib/`, extension control/sql files into
  `$PGSYS/usr/share/postgresql/15/extension/`.
- The Debian postinst normally wires `postgis.control` via
  update-alternatives; rootless we replicate it with
  `ln -sf postgis-3.control postgis.control` (same for the other modules).
- The debs + a `restore-postgis.sh` rehydration script persist at
  `/mnt/agents/toolchains/postgis-debs/` — any future restore re-runs the
  script and exports the printed `LD_LIBRARY_PATH` before `initdb`/`pg_ctl`.

Live evidence (PG15 on :55440, socket /tmp/pgsock40):

```
CREATE EXTENSION postgis;  -- OK
SELECT postgis_full_version();
-- POSTGIS="3.3.2 4975da8" [EXTENSION] PGSQL="150" GEOS="3.11.1-CAPI-1.17.1"
-- PROJ="9.1.1" LIBXML="2.9.14" LIBJSON="0.16" LIBPROTOBUF="1.4.1"
-- WAGYU="0.5.0 (Internal)"
```

Migration `0010_postgis.sql` applies cleanly (`geo_point` + GiST index
`geo_point_geog_gist`). `go test ./internal/geo -run TestPostGIS -v` runs
(not skips) against `TEST_DATABASE_URL=postgres://...@127.0.0.1:55440/...`
and proves the KNN path twice: `pg_extension.extversion = 3.3.2`, and
EXPLAIN with `enable_sort=off` — where the only legal plan is the
index-backed KNN ordering:

```
Limit
  ->  Index Scan using geo_point_geog_gist on geo_point
        Order By: (geog <-> '0101000020E6100000...'::geography)
        Filter: ((kind = 'branch') AND (tenant_id = 'geo-test'))
```

The member-svc geo routes were also exercised live against the PostGIS
instance (transcript: nearest ascending with `distance_source`, coverage,
400s for `lat=91` / `lng=181` / `k=abc`, `X-Geo-Outside-Nigeria: 1` on a
London query, and `geo_point` mirror rows verified via psql).

## Wave 29 Track C — Geocoding seam (Nominatim)

- `internal/geo/geocode.go` — `Geocoder`, a Nominatim-compatible
  (`GET {GEOCODE_URL}/search?q=...&format=jsonv2&limit=1`) client. Env
  `GEOCODE_URL` unset ⇒ `NewGeocoderFromEnv()` returns nil ⇒ disabled
  everywhere. Honours the Nominatim usage policy: identifying
  `User-Agent: PFAEngine/1.0 (branch geocoding; ...)` and a self-imposed
  1 req/s throttle (mutex + last-call timestamp, verified by
  `TestGeocodeThrottle`). 5 s timeout; every failure mode (HTTP error,
  malformed JSON, empty result, impossible coordinates) is a soft-fail
  (`ok=false`) — geocoding is advisory and never fails a request.
- Wiring (`cmd/member-svc/geo.go`): `branchAdd` resolves coordinates when
  the branch carries none and the client is enabled, persists them via
  `branch.Engine.SetCoords` (snapshot-persisted like `AddBranch`), then the
  existing PostGIS write-through mirrors them. Explicit endpoint
  `POST /api/v1/branches/{id}/geocode` (staff) re-resolves one branch for
  backfill — 503 `GEOCODING_DISABLED` when the client is off, 404 for
  unknown branches, `{branch, geocoded}` otherwise; audits `BRANCH_GEOCODED`.
- `scripts/geocode-backfill.sh` — reads `/api/v1/geo/coverage`, iterates
  states where `branches > has_geo`, and geocodes each zero-coordinate
  branch through the endpoint, throttled (`THROTTLE_S`, default 1 s);
  prints attempted/resolved/failed and post-backfill coverage.
- Evidence: unit tests use an httptest fixture only (no live calls). One
  honest live call to the public Nominatim resolved
  "Tafawa Balewa Square, Lagos Island, Lagos, Nigeria" →
  `lat=6.4470740, lon=3.4015101`; a live member-svc with
  `GEOCODE_URL=https://nominatim.openstreetmap.org` geocoded a coordinateless
  branch add to exactly those coordinates and mirrored them into
  `geo_point`. The backfill script ran live against the same service
  (unresolvable fixture address reported honestly as `geocoded=false`).

## Wave 29 Track C — Routing seam (OSRM/BRouter)

- `internal/geo/routing.go` — `Router`, an OSRM/BRouter-compatible client:
  `route/v1/{profile}` (distance km + duration s) and
  `table/v1/{profile}?sources=0&annotations=distance` (one-to-many),
  driving profile, 4 s timeout. Env `ROUTING_URL` unset ⇒ nil ⇒ disabled.
- Wiring: `geo.Engine.SetRouter` (member-svc wires `NewRouterFromEnv()`).
  `Nearest` keeps its existing PostGIS KNN / haversine selection; when a
  router is enabled it re-scores the result distances with the table
  service and marks provenance via the additive response field
  `distance_source`: `"osrm"` (road network) or `"haversine"`
  (great-circle — in-memory scan or PostGIS spheroid `ST_Distance`).
  Results are re-sorted after re-scoring. Any routing failure (timeout,
  malformed payload, OSRM null cell = unreachable) fails open to the
  great-circle numbers with `distance_source: "haversine"`.
- Tests (`internal/geo/routing_test.go`): httptest fixtures for route +
  table happy paths; the overlay test asserts distances are replaced and
  marked `osrm`; timeout/malformed/null-cell/disabled all assert fail-open
  behaviour with haversine numbers and provenance.
- Live evidence: with `ROUTING_URL=https://router.project-osrm.org`
  (public demo), `GET /api/v1/geo/branches/nearest?lat=6.4541&lng=3.3947`
  returned road distances — Lagos Island HQ 0.00 km, Ikeja 21.95 km
  (vs ~18 km great-circle), Abuja 732.10 km (vs ~528 km) — every result
  marked `"distance_source":"osrm"`.
