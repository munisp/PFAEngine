#!/usr/bin/env python3
"""Hermetic static validator for the Cilium policy layer.

Validates deploy/k8s/cilium/network-policies.yaml (CiliumNetworkPolicy,
cilium.io/v2) and deploy/k8s/cilium/tetragon.yaml (TracingPolicyNamespaced,
cilium.io/v1alpha1) against the actual deploy surface — no cluster, no
cilium CLI required. This is the *config* tier of the eBPF verification
story (see docs/CILIUM-EBPF.md "Wave 31"); live verification belongs to the
CI live-stack / first EKS bring-up.

Stdlib-only, except PyYAML (imported; not vendored). Same convention as
scripts/validate-apisix.py:

    PYTHONPATH=/mnt/agents/toolchains/pylib/lib/python3.12/site-packages \
        python3 scripts/validate-cilium.py

Exits 0 when the policy set is internally consistent and matches the deploy
surface; exits 1 with a list of violations. Warnings do not fail the run.

Checks:
  1. Every policy YAML document parses; apiVersion/kind combos are valid
     (cilium.io/v2 CiliumNetworkPolicy/CiliumClusterwideNetworkPolicy for
     network policies; cilium.io/v1alpha1 TracingPolicyNamespaced for
     Tetragon).
  2. No duplicate policy names (per kind+namespace).
  3. Default-deny posture present: a policy selecting ALL endpoints with
     enableDefaultDeny.ingress AND .egress.
  4. Selectors: every `app` label referenced by any selector
     (matchLabels or matchExpressions In) must exist in the k8s deploy
     surface (deploy/k8s/*.yaml pod-template labels). Labels that exist
     only as docker-compose services (the data tier: postgres, kafka,
     temporal, minio, opensearch, ollama, falkordb, mlflow) are a WARNING,
     not an error — those policies are inert until the data tier runs
     in-cluster (or gets operator-managed); deleting them would silently
     unprotect the crown jewels on first in-cluster data-tier deploy.
     A label found NEITHER in k8s NOR compose is a hard ERROR (typo /
     dangling selector).
  5. Ports: every toPorts port must be a listener in the port matrix —
     the union of k8s containerPorts (services.yaml/base.yaml) and
     docker-compose container-side ports — or one of the well-known
     externals (53 kube-dns, 443 world egress). Port 8095 must appear
     NOWHERE: reconciliation listens on container 8085 in-cluster; 8095 is
     a compose host-side publish remap only (see the header note in
     network-policies.yaml).
  6. Tetragon: every policy is TracingPolicyNamespaced pinned to
     namespace "pfaengine", carries at least one kprobe/tracepoint,
     and policy names are unique.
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
        "python3 scripts/validate-cilium.py\n"
    )
    sys.exit(2)

ROOT = Path(__file__).resolve().parent.parent
POLICIES_YAML = ROOT / "deploy" / "k8s" / "cilium" / "network-policies.yaml"
TETRAGON_YAML = ROOT / "deploy" / "k8s" / "cilium" / "tetragon.yaml"
COMPOSE_YAML = ROOT / "deploy" / "docker-compose.yml"
K8S_DIR = ROOT / "deploy" / "k8s"

NAMESPACE = "pfaengine"
CNP_KINDS = {"CiliumNetworkPolicy", "CiliumClusterwideNetworkPolicy"}
TETRAGON_KINDS = {"TracingPolicy", "TracingPolicyNamespaced"}
# Well-known non-workload ports allowed in policies: cluster DNS and
# FQDN-pinned world egress (vendor APIs). Everything else must be a
# listener in the k8s/compose port matrix.
EXTERNAL_PORTS = {"53", "443"}

errors: list[str] = []
warnings: list[str] = []


def fail(msg: str) -> None:
    errors.append(msg)


def warn(msg: str) -> None:
    warnings.append(msg)


def load_documents(path: Path) -> list[dict]:
    """Parse a multi-doc YAML file; tolerate trailing comment-only docs."""
    raw = path.read_text()
    docs = []
    for i, doc in enumerate(yaml.safe_load_all(raw), start=1):
        if doc is None:  # trailing `---` followed by comments only
            continue
        if not isinstance(doc, dict):
            fail(f"{path.name}: document {i} is not a mapping")
            continue
        docs.append(doc)
    return docs


def k8s_pod_labels() -> set[str]:
    """All `app: <svc>` labels on pod templates in the k8s deploy surface."""
    labels: set[str] = set()
    for f in sorted(K8S_DIR.glob("*.yaml")):
        try:
            docs = load_documents(f)
        except yaml.YAMLError as e:  # pragma: no cover
            fail(f"{f.name}: YAML parse error: {e}")
            continue
        for doc in docs:
            for node in _walk(doc):
                if isinstance(node, dict):
                    lab = node.get("labels")
                    if isinstance(lab, dict) and isinstance(lab.get("app"), str):
                        labels.add(lab["app"])
    return labels


def compose_services() -> tuple[set[str], set[str]]:
    """Compose service names and the set of container-side listener ports."""
    raw = COMPOSE_YAML.read_text()
    names = set(re.findall(r"(?m)^  ([a-z0-9-]+):\s*$", raw))
    # container-side port of every "host:container" mapping
    ports = set(re.findall(r'"\d+:(\d+)"', raw))
    ports |= set(re.findall(r'(?m)^\s+-\s+"?\d+:(\d+)"?\s*$', raw))
    return names, ports


def k8s_container_ports() -> set[str]:
    ports: set[str] = set()
    for f in sorted(K8S_DIR.glob("*.yaml")):
        for doc in load_documents(f):
            for node in _walk(doc):
                if isinstance(node, dict) and "containerPort" in node:
                    ports.add(str(node["containerPort"]))
    return ports


def _walk(node):
    """Yield every node in a nested dict/list structure (pre-order)."""
    yield node
    if isinstance(node, dict):
        for v in node.values():
            yield from _walk(v)
    elif isinstance(node, list):
        for v in node:
            yield from _walk(v)


def selector_app_labels(node) -> set[str]:
    """Collect `app` label values referenced by selectors/matchLabels/
    matchExpressions anywhere in the policy document."""
    out: set[str] = set()
    for sub in _walk(node):
        if not isinstance(sub, dict):
            continue
        ml = sub.get("matchLabels")
        if isinstance(ml, dict) and isinstance(ml.get("app"), str):
            out.add(ml["app"])
        me = sub.get("matchExpressions")
        if isinstance(me, list):
            for expr in me:
                if isinstance(expr, dict) and expr.get("key") == "app":
                    for v in expr.get("values") or []:
                        out.add(str(v))
    return out


def policy_ports(doc) -> list[tuple[str, str]]:
    """All (port, protocol) tuples in toPorts blocks of a CNP document."""
    out: list[tuple[str, str]] = []
    for sub in _walk(doc):
        if isinstance(sub, dict) and "ports" in sub and isinstance(sub["ports"], list):
            for p in sub["ports"]:
                if isinstance(p, dict) and "port" in p:
                    out.append((str(p["port"]), str(p.get("protocol", "ANY"))))
    return out


def main() -> int:
    policies = load_documents(POLICIES_YAML)
    tetragon = load_documents(TETRAGON_YAML)
    k8s_labels = k8s_pod_labels()
    k8s_ports = k8s_container_ports()
    compose_names, compose_ports = compose_services()
    port_matrix = k8s_ports | compose_ports | EXTERNAL_PORTS

    if not policies:
        fail("network-policies.yaml: no CiliumNetworkPolicy documents parsed")
    if not tetragon:
        fail("tetragon.yaml: no TracingPolicy documents parsed")

    # 1+2. apiVersion/kind validity and duplicate names.
    seen: set[tuple[str, str, str]] = set()
    cnp_docs = []
    for doc in policies:
        api, kind = doc.get("apiVersion"), doc.get("kind")
        meta = doc.get("metadata") or {}
        name, ns = meta.get("name", "<unnamed>"), meta.get("namespace", "")
        if api != "cilium.io/v2" or kind not in CNP_KINDS:
            fail(f"network-policies.yaml: {name}: invalid apiVersion/kind "
                 f"{api}/{kind} (want cilium.io/v2 {sorted(CNP_KINDS)})")
            continue
        if kind == "CiliumNetworkPolicy" and ns != NAMESPACE:
            fail(f"{name}: namespaced CNP must live in namespace "
                 f"{NAMESPACE!r} (found {ns!r})")
        key = (kind, ns, name)
        if key in seen:
            fail(f"duplicate policy name: {kind} {ns}/{name}")
        seen.add(key)
        if not isinstance(doc.get("spec"), dict):
            fail(f"{name}: missing spec")
            continue
        cnp_docs.append(doc)

    # 3. Default-deny posture (ingress AND egress) on a select-all policy.
    posture = None
    for doc in cnp_docs:
        spec = doc["spec"]
        if spec.get("endpointSelector", {}) == {} and spec.get("enableDefaultDeny"):
            posture = spec["enableDefaultDeny"]
    if not posture:
        fail("no select-all policy with enableDefaultDeny found "
             "(zero-trust posture missing)")
    else:
        if not posture.get("ingress"):
            fail("default-deny posture missing enableDefaultDeny.ingress")
        if not posture.get("egress"):
            fail("default-deny posture missing enableDefaultDeny.egress")

    # 4. Selector label existence.
    for doc in cnp_docs:
        name = (doc.get("metadata") or {}).get("name", "<unnamed>")
        for label in sorted(selector_app_labels(doc.get("spec"))):
            if label in k8s_labels:
                continue
            if label in compose_names:
                warn(f"{name}: selector 'app: {label}' exists only in "
                     "docker-compose (data tier not in k8s manifests) — "
                     "policy is inert until the tier runs in-cluster; "
                     "kept deliberately (see validator docstring, check 4)")
            else:
                fail(f"{name}: selector references 'app: {label}' which "
                     "exists in NEITHER deploy/k8s/*.yaml NOR "
                     "docker-compose.yml (dangling selector)")

    # 5. Port matrix.
    for doc in cnp_docs:
        name = (doc.get("metadata") or {}).get("name", "<unnamed>")
        for port, proto in policy_ports(doc):
            if port == "8095":
                fail(f"{name}: references port 8095 — reconciliation "
                     "listens on 8085 in-cluster; 8095 is the compose "
                     "host-side remap only")
            elif port not in port_matrix:
                fail(f"{name}: port {port}/{proto} is not a listener in "
                     "the k8s/compose port matrix")

    # 6. Tetragon policies.
    tseen: set[str] = set()
    for doc in tetragon:
        api, kind = doc.get("apiVersion"), doc.get("kind")
        meta = doc.get("metadata") or {}
        name, ns = meta.get("name", "<unnamed>"), meta.get("namespace", "")
        if api != "cilium.io/v1alpha1" or kind not in TETRAGON_KINDS:
            fail(f"tetragon.yaml: {name}: invalid apiVersion/kind "
                 f"{api}/{kind} (want cilium.io/v1alpha1 "
                 f"{sorted(TETRAGON_KINDS)})")
            continue
        if kind == "TracingPolicyNamespaced" and ns != NAMESPACE:
            fail(f"tetragon.yaml: {name}: TracingPolicyNamespaced must be "
                 f"pinned to namespace {NAMESPACE!r} (found {ns!r})")
        if name in tseen:
            fail(f"tetragon.yaml: duplicate policy name {name}")
        tseen.add(name)
        spec = doc.get("spec")
        if not isinstance(spec, dict):
            fail(f"tetragon.yaml: {name}: missing spec")
            continue
        hooks = [k for k in ("kprobes", "tracepoints", "lsms", "uprobes")
                 if spec.get(k)]
        if not hooks:
            fail(f"tetragon.yaml: {name}: no kprobes/tracepoints/lsms/"
                 "uprobes — policy would match nothing")
        # podSelector app labels, when present, must also be real.
        for label in sorted(selector_app_labels(spec.get("podSelector"))):
            if label not in k8s_labels and label not in compose_names:
                fail(f"tetragon.yaml: {name}: podSelector references "
                     f"'app: {label}' found nowhere in the deploy surface")
            elif label not in k8s_labels:
                warn(f"tetragon.yaml: {name}: podSelector 'app: {label}' "
                     "is compose-only (data tier)")

    print_report(len(policies), len(tetragon), k8s_labels, port_matrix)
    return 1 if errors else 0


def print_report(npol, ntet, k8s_labels, port_matrix) -> None:
    print(f"k8s pod labels:  {sorted(k8s_labels)}")
    print(f"port matrix:     {sorted(port_matrix, key=lambda p: int(p))}")
    print(f"network policy documents: {npol}, tetragon documents: {ntet}")
    for w in warnings:
        print(f"WARN:  {w}")
    for e in errors:
        print(f"ERROR: {e}")
    print("VALIDATION " + ("FAILED" if errors else "OK"))


if __name__ == "__main__":
    sys.exit(main())
