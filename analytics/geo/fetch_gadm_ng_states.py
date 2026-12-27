"""Fetch GADM 4.1 level-1 Nigeria boundaries -> ng_states.geo.json.

Downloads https://geodata.ucdavis.edu/gadm/gadm4.1/json/gadm41_NGA_1.json
and rewrites it into the schema the platform jobs and selftest expect:

  properties.state_code  -- 2-letter code used across PFAEngine
                            (matches internal/geo and the staff portal;
                            derived from GADM NAME_1 via an explicit map —
                            GADM ISO_1 suffixes differ for Kebbi/Kogi/
                            Nasarawa and FCT has no ISO_1 at all)
  properties.state_name  -- canonical display name ("FCT", "Akwa Ibom"...)
  geometry               -- GADM MultiPolygon, EPSG:4326, unmodified

LICENCE (recorded in docs/GEOSPATIAL.md): GADM data is free for academic
and non-commercial use; redistribution/commercial use requires prior
permission (https://gadm.org/license.html). Attribution required:
"Data from GADM (https://gadm.org), version 4.1."

Run:
  python3 analytics/geo/fetch_gadm_ng_states.py \
      [--input /tmp/gadm41_NGA_1.json] [--out analytics/geo/ng_states.geo.json]
"""
from __future__ import annotations

import argparse
import json
import urllib.request
from pathlib import Path

GADM_URL = "https://geodata.ucdavis.edu/gadm/gadm4.1/json/gadm41_NGA_1.json"

# GADM NAME_1 -> (PFAEngine state_code, display name). Kept explicit so a
# GADM upstream rename fails loudly instead of silently mis-assigning.
NAME_MAP: dict[str, tuple[str, str]] = {
    "Abia": ("AB", "Abia"), "Adamawa": ("AD", "Adamawa"),
    "AkwaIbom": ("AK", "Akwa Ibom"), "Anambra": ("AN", "Anambra"),
    "Bauchi": ("BA", "Bauchi"), "Bayelsa": ("BY", "Bayelsa"),
    "Benue": ("BE", "Benue"), "Borno": ("BO", "Borno"),
    "CrossRiver": ("CR", "Cross River"), "Delta": ("DE", "Delta"),
    "Ebonyi": ("EB", "Ebonyi"), "Edo": ("ED", "Edo"),
    "Ekiti": ("EK", "Ekiti"), "Enugu": ("EN", "Enugu"),
    "FederalCapitalTerritory": ("FC", "FCT"), "Gombe": ("GO", "Gombe"),
    "Imo": ("IM", "Imo"), "Jigawa": ("JI", "Jigawa"),
    "Kaduna": ("KD", "Kaduna"), "Kano": ("KN", "Kano"),
    "Katsina": ("KT", "Katsina"), "Kebbi": ("KB", "Kebbi"),
    "Kogi": ("KG", "Kogi"), "Kwara": ("KW", "Kwara"),
    "Lagos": ("LA", "Lagos"), "Nasarawa": ("NS", "Nasarawa"),
    "Niger": ("NI", "Niger"), "Ogun": ("OG", "Ogun"),
    "Ondo": ("ON", "Ondo"), "Osun": ("OS", "Osun"),
    "Oyo": ("OY", "Oyo"), "Plateau": ("PL", "Plateau"),
    "Rivers": ("RI", "Rivers"), "Sokoto": ("SO", "Sokoto"),
    "Taraba": ("TA", "Taraba"), "Yobe": ("YO", "Yobe"),
    "Zamfara": ("ZA", "Zamfara"),
}

ATTRIBUTION = (
    "Data from GADM (https://gadm.org), version 4.1 "
    "(gadm41_NGA_1.json, level-1 administrative boundaries). GADM licence: "
    "free for academic and other non-commercial use; redistribution or "
    "commercial use requires prior written permission "
    "(https://gadm.org/license.html). Attribution required."
)


def transform(gadm: dict) -> dict:
    feats_in = gadm["features"]
    assert len(feats_in) == 37, f"want 37 GADM features, got {len(feats_in)}"
    feats_out = []
    for f in feats_in:
        name = f["properties"]["NAME_1"]
        code, display = NAME_MAP[name]  # KeyError = loud failure, by design
        feats_out.append({
            "type": "Feature",
            "properties": {
                "state_code": code,
                "state_name": display,
                "gadm_gid_1": f["properties"]["GID_1"],
                "simplified": False,
            },
            "geometry": f["geometry"],
        })
    codes = [f["properties"]["state_code"] for f in feats_out]
    assert len(set(codes)) == 37, "duplicate state codes after mapping"
    return {
        "type": "FeatureCollection",
        "name": "ng_states_gadm_4_1",
        "metadata": {
            "source": GADM_URL,
            "attribution": ATTRIBUTION,
            "crs": "EPSG:4326",
            "states": 37,
        },
        "features": feats_out,
    }


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--input", type=Path, default=None,
                    help="local GADM json (default: download from GADM_URL)")
    ap.add_argument("--out", type=Path,
                    default=Path(__file__).resolve().parent / "ng_states.geo.json")
    args = ap.parse_args()
    if args.input:
        gadm = json.loads(args.input.read_text())
    else:
        with urllib.request.urlopen(GADM_URL, timeout=120) as r:
            gadm = json.loads(r.read())
    out = transform(gadm)
    args.out.write_text(json.dumps(out, separators=(",", ":")))
    print(f"wrote {args.out} "
          f"({len(out['features'])} features, {args.out.stat().st_size} bytes)")


if __name__ == "__main__":
    main()
