"""Build a small, deterministic bronze fixture lake for the Sedona geo job.

Hand-builds parquet via pyarrow (same writer lakeio uses) so
`sedona_job.py` can run end-to-end without a live Postgres:

  <lake>/bronze/member/dt=<DT>/*.parquet
      columns: id, tenant_id, pin, nin_hash, bvn_hash, status, fund_code,
               created_at, state_code (nullable), lat, lng (nullable)
      -- state_code/lat/lng mirror the OPTIONAL geo columns sedona_job.py
         supports on the member feed; production extraction of the real
         member table (db/migrations/0002_tranche6.sql) has neither, in
         which case the job falls back to its spatial-join path.
  <lake>/bronze/geo_point/dt=<DT>/*.parquet
      columns: kind, tenant_id, entity_id, geog (WKB binary), updated_at
      -- mirrors db/migrations/0010_postgis.sql; geog is stored as WKB
         (little-endian Point) exactly as ST_AsBinary(geog) would emit.

Points are generated procedurally: for each state we sample inside the
state polygon's bbox and keep only points the polygon CONTAINS (shapely),
so the expected per-state assignment is known by construction and can be
verified independently (see verify_geo_coverage.py / docs/GEOSPATIAL.md).

Run:
  PYTHONPATH=analytics python3 analytics/geo/build_fixture_lake.py \
      --lake /tmp/lake-fixture --dt 2025-01-31 --seed 42
"""
from __future__ import annotations

import argparse
import json
import random
import struct
from datetime import datetime, timezone
from pathlib import Path

import pyarrow as pa
import pyarrow.parquet as pq
from shapely.geometry import Point, shape

HERE = Path(__file__).resolve().parent
TENANT = "tenant-demo"

# (state_code, members_with_coords, members_declared_only, branches)
# "declared_only" rows carry state_code but no coordinates — they exercise
# the coalesce(state_code, spatial_join) path in sedona_job.py.
FIXTURE_PLAN: list[tuple[str, int, int, int]] = [
    ("LA", 140, 12, 4),   # Lagos — dense
    ("FC", 70, 6, 2),     # FCT Abuja
    ("KN", 55, 5, 1),     # Kano
    ("RI", 45, 4, 1),     # Rivers (Port Harcourt)
    ("OY", 28, 3, 1),     # Oyo (Ibadan)
    ("KD", 22, 2, 1),     # Kaduna
    ("BO", 15, 0, 0),     # Borno — coverage gap: members, zero branches
    ("YO", 9, 0, 0),      # Yobe — coverage gap
    ("PL", 12, 1, 0),     # Plateau — coverage gap
    ("EN", 10, 1, 1),     # Enugu
]

# Branch coordinates (real city locations, hand-checked).
BRANCH_SITES: dict[str, list[tuple[str, float, float]]] = {
    "LA": [("Lagos Island", 3.3947, 6.4541), ("Ikeja", 3.3515, 6.6018),
           ("Victoria Island", 3.4200, 6.4281), ("Surulere", 3.3560, 6.4960)],
    "FC": [("Abuja CBD", 7.4951, 9.0579), ("Wuse", 7.4760, 9.0765)],
    "KN": [("Kano City", 8.5910, 12.0022)],
    "RI": [("Port Harcourt", 7.0134, 4.8156)],
    "OY": [("Ibadan", 3.9470, 7.3775)],
    "KD": [("Kaduna", 7.4165, 10.5105)],
    "EN": [("Enugu", 7.4950, 6.4400)],
}


def _wkb_point(lng: float, lat: float) -> bytes:
    """Little-endian WKB for a 2D Point (what ST_AsBinary emits)."""
    return struct.pack("<bIdd", 1, 1, lng, lat)


def _sample_in_polygon(poly, rng: random.Random, n: int) -> list[tuple[float, float]]:
    """n (lat, lng) points uniformly rejected-sampled inside `poly`."""
    minx, miny, maxx, maxy = poly.bounds
    out: list[tuple[float, float]] = []
    attempts = 0
    while len(out) < n:
        attempts += 1
        if attempts > n * 4000:
            raise RuntimeError(f"sampling stuck for polygon bounds {poly.bounds}")
        x = rng.uniform(minx, maxx)
        y = rng.uniform(miny, maxy)
        if poly.contains(Point(x, y)):
            out.append((y, x))
    return out


def build(lake: Path, dt: str, seed: int, states_path: Path) -> dict:
    rng = random.Random(seed)
    feats = json.loads(states_path.read_text())["features"]
    polys = {f["properties"]["state_code"]: shape(f["geometry"]) for f in feats}

    members = {"id": [], "tenant_id": [], "pin": [], "nin_hash": [],
               "bvn_hash": [], "status": [], "fund_code": [], "created_at": [],
               "state_code": [], "lat": [], "lng": []}
    geo = {"kind": [], "tenant_id": [], "entity_id": [], "geog": [],
           "updated_at": []}
    now = datetime(2025, 1, 31, 12, 0, tzinfo=timezone.utc)

    expected: dict[str, dict] = {}
    mid = 0
    for code, n_geo, n_decl, n_br in FIXTURE_PLAN:
        poly = polys[code]
        pts = _sample_in_polygon(poly, rng, n_geo)
        for lat, lng in pts:  # coords present, state_code NULL -> spatial join
            mid += 1
            members["id"].append(f"m-{mid:04d}")
            members["tenant_id"].append(TENANT)
            members["pin"].append(f"PEN{mid:09d}")
            members["nin_hash"].append(None)
            members["bvn_hash"].append(None)
            members["status"].append("ACTIVE")
            members["fund_code"].append("FUND_II")
            members["created_at"].append(now)
            members["state_code"].append(None)
            members["lat"].append(lat)
            members["lng"].append(lng)
        for _ in range(n_decl):  # declared state only, no coords
            mid += 1
            members["id"].append(f"m-{mid:04d}")
            members["tenant_id"].append(TENANT)
            members["pin"].append(f"PEN{mid:09d}")
            members["nin_hash"].append(None)
            members["bvn_hash"].append(None)
            members["status"].append("ACTIVE")
            members["fund_code"].append("FUND_II")
            members["created_at"].append(now)
            members["state_code"].append(code)
            members["lat"].append(None)
            members["lng"].append(None)
        for i, (name, lng, lat) in enumerate(BRANCH_SITES.get(code, [])[:n_br]):
            geo["kind"].append("branch")
            geo["tenant_id"].append(TENANT)
            geo["entity_id"].append(f"br-{code.lower()}-{i + 1}")
            geo["geog"].append(_wkb_point(lng, lat))
            geo["updated_at"].append(now)
        expected[code] = {"members": n_geo + n_decl,
                          "branches": n_br, "geocoded_branches": n_br}

    # A non-branch geo_point to prove the kind='branch' filter works, and
    # one point outside Nigeria (Diaspora member device ping) that must not
    # be counted in any state.
    geo["kind"].append("agent")
    geo["tenant_id"].append(TENANT)
    geo["entity_id"].append("ag-london-1")
    geo["geog"].append(_wkb_point(-0.1276, 51.5072))
    geo["updated_at"].append(now)
    mid += 1
    members["id"].append(f"m-{mid:04d}")
    members["tenant_id"].append(TENANT)
    members["pin"].append(f"PEN{mid:09d}")
    members["nin_hash"].append(None)
    members["bvn_hash"].append(None)
    members["status"].append("ACTIVE")
    members["fund_code"].append("FUND_II")
    members["created_at"].append(now)
    members["state_code"].append(None)
    members["lat"].append(51.5072)  # London — outside all polygons
    members["lng"].append(-0.1276)

    m_schema = pa.schema([
        ("id", pa.string()), ("tenant_id", pa.string()), ("pin", pa.string()),
        ("nin_hash", pa.string()), ("bvn_hash", pa.string()),
        ("status", pa.string()), ("fund_code", pa.string()),
        ("created_at", pa.timestamp("us", tz="UTC")),
        ("state_code", pa.string()), ("lat", pa.float64()),
        ("lng", pa.float64()),
    ])
    g_schema = pa.schema([
        ("kind", pa.string()), ("tenant_id", pa.string()),
        ("entity_id", pa.string()), ("geog", pa.binary()),
        ("updated_at", pa.timestamp("us", tz="UTC")),
    ])

    mdir = lake / "bronze" / "member" / f"dt={dt}"
    gdir = lake / "bronze" / "geo_point" / f"dt={dt}"
    mdir.mkdir(parents=True, exist_ok=True)
    gdir.mkdir(parents=True, exist_ok=True)
    pq.write_table(pa.Table.from_pydict(members, schema=m_schema),
                   mdir / "part-fixture.parquet")
    pq.write_table(pa.Table.from_pydict(geo, schema=g_schema),
                   gdir / "part-fixture.parquet")

    return {"lake": str(lake), "dt": dt, "seed": seed,
            "member_rows": len(members["id"]),
            "geo_point_rows": len(geo["kind"]), "expected": expected}


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--lake", type=Path, default=Path("/tmp/lake-fixture"))
    ap.add_argument("--dt", default="2025-01-31")
    ap.add_argument("--seed", type=int, default=42)
    ap.add_argument("--states", type=Path, default=HERE / "ng_states.geo.json",
                    help="state polygons used to sample members inside")
    ap.add_argument("--expect-out", type=Path, default=None,
                    help="write the expected-count JSON for verification")
    args = ap.parse_args()
    result = build(args.lake, args.dt, args.seed, args.states)
    out = args.expect_out or (args.lake / "geo_fixture_expected.json")
    out.write_text(json.dumps(result, indent=2))
    print(json.dumps({k: v for k, v in result.items() if k != "expected"},
                     indent=2))
    print(f"expected counts written to {out}")


if __name__ == "__main__":
    main()
