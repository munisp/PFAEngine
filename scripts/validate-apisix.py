#!/usr/bin/env python3
"""Hermetic static validator for deploy/apisix/{apisix.yaml,config.yaml}.

Stdlib-only, except PyYAML (imported; not vendored). In this repo's CI
toolchain PyYAML is available via:

    PYTHONPATH=/mnt/agents/toolchains/pylib/lib/python3.12/site-packages \
        python3 scripts/validate-apisix.py

Exits 0 when the standalone route table is internally consistent and
matches the gateway mount surface; exits 1 with a list of violations.

Checks (several encode bugs caught by the live 3.16 verification run,
see docs/APISIX.md "Live verification"):
  1. apisix.yaml ends with #END (file-driven standalone refuses to load
     the file otherwise).
  2. Every route upstream_id resolves to a declared upstream.
  3. Every route has non-empty uris (and non-empty methods when the key
     is present).
  4. Every real-ip plugin sets trusted_addresses.
  5. limit-req sets `key` (required by the APISIX 3.x schema — routes
     without it are rejected at load time).
  6. response-rewrite bodies contain no $variable references (the plugin
     interpolates headers only; a literal "$status" would be shipped).
  7. Consumer key-auth keys use the $ENV:// reference scheme (never
     committed literals).
  8. No two routes declare the same URI with intersecting methods and
     different upstreams (ambiguous radixtree overlap). Exact/prefix
     routes shadowed by the /api/* catch-all are fine — longest match
     wins by design.
  9. config.yaml: role=data_plane + role_data_plane.config_provider=yaml
     (file-driven standalone) and, under that role, enable_admin must be
     false — APISIX forces it off and any deployment.admin block is inert.
 10. Every /api/* mount prefix in cmd/api-gateway/main.go is covered by
     an apisix route (exact/prefix) or by the catch-all.
 11. Every upstream declares a keepalive_pool (Wave 31 — without it each
     proxied request pays a fresh TCP connect) with positive
     size/idle_timeout/requests.
 12. No duplicate YAML keys anywhere in apisix.yaml — PyYAML silently
     keeps the last, so a duplicated plugin name inside one route's
     `plugins` map (or a duplicated route field) would load a config
     different from what the file appears to say.
 13. key-auth consistency: a route enabling key-auth requires at least
     one declared consumer, and every consumer must carry key-auth with
     a key (count is reported).
"""
from __future__ import annotations

import re
import sys
from pathlib import Path

try:
    import yaml  # type: ignore
except ImportError:  # pragma: no cover
    sys.stderr.write(
        "PyYAML not importable. Run with the toolchain site-packages, e.g.\n"
        "  PYTHONPATH=/mnt/agents/toolchains/pylib/lib/python3.12/site-packages "
        "python3 scripts/validate-apisix.py\n"
    )
    sys.exit(2)

ROOT = Path(__file__).resolve().parent.parent
APISIX_YAML = ROOT / "deploy" / "apisix" / "apisix.yaml"
CONFIG_YAML = ROOT / "deploy" / "apisix" / "config.yaml"
GATEWAY_MAIN = ROOT / "cmd" / "api-gateway" / "main.go"

errors: list[str] = []
warnings: list[str] = []


def fail(msg: str) -> None:
    errors.append(msg)


def warn(msg: str) -> None:
    warnings.append(msg)


# 12. Duplicate-key detection. yaml.SafeLoader silently keeps the LAST
# occurrence of a repeated mapping key — a duplicated plugin name inside
# one route's `plugins` map would load differently from what the file
# appears to say. This loader records every duplicate instead.
class DupCheckLoader(yaml.SafeLoader):
    """SafeLoader that records duplicate mapping keys."""


duplicates: list[str] = []


def _construct_mapping_dupcheck(loader: DupCheckLoader,
                                node: "yaml.MappingNode",
                                deep: bool = False) -> dict:
    loader.flatten_mapping(node)
    mapping: dict = {}
    for key_node, value_node in node.value:
        key = loader.construct_object(key_node, deep=True)
        if key in mapping:
            duplicates.append(
                f"duplicate key {key!r} at apisix.yaml line "
                f"{key_node.start_mark.line + 1}"
            )
        mapping[key] = loader.construct_object(value_node, deep=True)
    return mapping


DupCheckLoader.add_constructor(
    yaml.resolver.BaseResolver.DEFAULT_MAPPING_TAG,
    _construct_mapping_dupcheck,
)


def uri_matches(pattern: str, path: str) -> bool:
    """APISIX radixtree semantics: trailing /* is a prefix match."""
    if pattern.endswith("*"):
        return path.startswith(pattern[:-1])
    return path == pattern


def family_of(mount: str) -> str:
    """Reduce a Go mount to its static family prefix (cut at first {var})."""
    segs = mount.split("/")
    out = []
    for s in segs:
        if s.startswith("{"):
            break
        out.append(s)
    return "/".join(out) if out else mount


def main() -> int:
    raw = APISIX_YAML.read_text()
    cfg_raw = CONFIG_YAML.read_text()

    # 1. #END guard
    last_line = next((ln for ln in reversed(raw.splitlines()) if ln.strip()), "")
    if last_line.strip() != "#END":
        fail(f"apisix.yaml must end with #END (found {last_line!r})")

    # 12. Parse with the duplicate-key loader (SafeLoader semantics plus
    # duplicate recording).
    doc = yaml.load(re.sub(r"(?m)^#END\s*$", "", raw), Loader=DupCheckLoader)
    for d in duplicates:
        fail(d)
    if not isinstance(doc, dict):
        fail("apisix.yaml did not parse to a mapping")
        print_report()
        return 1

    upstream_list = doc.get("upstreams") or []
    upstreams = {u.get("id") for u in upstream_list}
    routes = doc.get("routes") or []
    consumers = doc.get("consumers") or []

    if not upstreams:
        fail("no upstreams declared")
    if not routes:
        fail("no routes declared")

    # 11. Upstream keepalive pools (Wave 31): every upstream must reuse
    # backend connections; a missing pool means a fresh TCP connect per
    # proxied request.
    for u in upstream_list:
        uid = u.get("id", "<no id>")
        pool = u.get("keepalive_pool")
        if pool is None:
            fail(
                f"upstream {uid}: no keepalive_pool — every proxied request "
                "pays a fresh TCP connect (add keepalive_pool: "
                "{size: 64, idle_timeout: 60, requests: 1000})"
            )
            continue
        for field in ("size", "idle_timeout", "requests"):
            v = pool.get(field)
            if not isinstance(v, (int, float)) or v <= 0:
                fail(f"upstream {uid}: keepalive_pool.{field} must be a positive number (found {v!r})")

    seen: dict[str, tuple[str, set]] = {}  # uri -> (route_id, methods)
    catch_all = None

    for r in routes:
        rid = r.get("id", "<no id>")
        uris = r.get("uris") or ([r["uri"]] if "uri" in r else [])
        if not uris:
            fail(f"route {rid}: empty uris")
        methods = set(r.get("methods") or [])
        if "methods" in r and not methods:
            fail(f"route {rid}: methods key present but empty")

        up = r.get("upstream_id")
        if up is not None and up not in upstreams:
            fail(f"route {rid}: upstream_id {up!r} not declared in upstreams")
        if up is None and "upstream" not in r and "service_id" not in r:
            fail(f"route {rid}: no upstream_id/upstream/service_id")

        for u in uris:
            if u == "/api/*":
                catch_all = r
            if u in seen:
                other_id, other_methods = seen[u]
                if (not methods or not other_methods or methods & other_methods):
                    other_up = next(
                        (x.get("upstream_id") for x in routes if x.get("id") == other_id),
                        None,
                    )
                    if other_up != up:
                        fail(
                            f"routes {other_id} and {rid} both declare {u} with "
                            "intersecting methods but different upstreams"
                        )
                    else:
                        warn(f"routes {other_id} and {rid} duplicate URI {u}")
            seen.setdefault(u, (rid, methods))

        plugins = r.get("plugins") or {}
        if "real-ip" in plugins:
            ta = (plugins["real-ip"] or {}).get("trusted_addresses")
            if not ta:
                fail(f"route {rid}: real-ip without trusted_addresses")
        if "limit-req" in plugins:
            lr = plugins["limit-req"] or {}
            if "key" not in lr:
                fail(
                    f"route {rid}: limit-req missing required `key` "
                    "(APISIX 3.x rejects the route at load time)"
                )
        if "response-rewrite" in plugins:
            body = str((plugins["response-rewrite"] or {}).get("body", ""))
            if re.search(r"\$[A-Za-z_]", body):
                fail(
                    f"route {rid}: response-rewrite body references a variable "
                    f"({body!r}); APISIX interpolates headers only"
                )

    # 7/13. consumers + key-auth consistency
    key_auth_routes = [
        r.get("id", "<no id>")
        for r in routes
        if "key-auth" in (r.get("plugins") or {})
    ]
    if key_auth_routes and not consumers:
        fail(
            f"routes {key_auth_routes} enable key-auth but no consumers "
            "are declared — every request would 401"
        )
    for c in consumers:
        name = c.get("username", "<no name>")
        ka = ((c.get("plugins") or {}).get("key-auth") or {})
        key = ka.get("key")
        if key is not None and not str(key).startswith("$ENV://"):
            fail(f"consumer {name}: key-auth key must use $ENV:// reference")
        # 13. A consumer that authenticates nothing is dead config; a
        # key-auth consumer without a key would reject everything.
        if not ka:
            warn(f"consumer {name}: no key-auth plugin (unused consumer?)")
        elif key is None:
            fail(f"consumer {name}: key-auth without a key")

    # 8. catch-all presence
    if catch_all is None:
        fail("no catch-all route for /api/* (api-via-gateway)")

    # 9. config.yaml role consistency (parsed leniently)
    cfg = yaml.safe_load(re.sub(r"(?m)^#END\s*$", "", cfg_raw)) or {}
    dep = cfg.get("deployment") or {}
    apisix_cfg = cfg.get("apisix") or {}
    role = dep.get("role")
    provider = ((dep.get("role_data_plane") or {}).get("config_provider")
                or (dep.get("role_traditional") or {}).get("config_provider"))
    if role != "data_plane" or provider != "yaml":
        fail(
            "config.yaml: file-driven standalone requires role=data_plane and "
            f"role_data_plane.config_provider=yaml (found role={role!r}, "
            f"provider={provider!r}); role=traditional+yaml is the API-driven "
            "mode that ignores apisix.yaml"
        )
    if role == "data_plane" and apisix_cfg.get("enable_admin"):
        fail(
            "config.yaml: enable_admin=true is forced off under role=data_plane "
            "(APISIX silently ignores it) — set enable_admin: false"
        )

    # 10. gateway mount coverage
    src = GATEWAY_MAIN.read_text()
    mounts = sorted(set(re.findall(r'"((?:/api)[^"]*)"', src)))
    route_patterns = [u for r in routes for u in (r.get("uris") or [])]
    uncovered = []
    for m in mounts:
        fam = family_of(m)
        if any(uri_matches(p, m) or uri_matches(p, fam + "/x")
               for p in route_patterns):
            continue
        uncovered.append(m)
    if uncovered:
        fail(
            "gateway mounts not covered by any apisix route or the catch-all: "
            + ", ".join(uncovered)
        )

    print_report(upstreams, routes, consumers, mounts)
    return 1 if errors else 0


def print_report(upstreams=None, routes=None, consumers=None, mounts=None) -> None:
    if upstreams is not None:
        print(f"upstreams: {sorted(upstreams)}")
        print(f"routes:    {len(routes)} "
              f"({', '.join(r.get('id', '?') for r in routes)})")
        print(f"consumers: {len(consumers)}")
        print(f"gateway mounts checked: {len(mounts)}")
    for w in warnings:
        print(f"WARN:  {w}")
    for e in errors:
        print(f"ERROR: {e}")
    print("VALIDATION " + ("FAILED" if errors else "OK"))


if __name__ == "__main__":
    sys.exit(main())
