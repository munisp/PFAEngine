# PFAEngine — Transport Security (TLS) Model

Wave 3 close-out of the "no TLS anywhere" audit finding. This document is
the canonical reference for how traffic is protected at each hop, how the
biometric sidecars are authenticated, and how to rotate certificates.

## Transport model at a glance

| Hop | Protection | Config |
|---|---|---|
| Client → api-gateway (edge) | **TLS 1.2+** terminated at the gateway, or at the k8s Ingress / cloud NLB in front of it | `TLS_CERT_FILE` / `TLS_KEY_FILE`; `deploy/k8s/ingress.yaml` + cert-manager |
| In-cluster service ↔ service | Plaintext HTTP **behind Cilium WireGuard** transparent encryption + default-deny NetworkPolicies | `deploy/k8s/cilium/values.yaml` (`encryption.type: wireguard`) |
| member-svc → kyc-service (:8105) | Shared-secret **bearer token** (biometric data, NDPA) | `KYC_SERVICE_TOKEN` on both sides |
| member-svc → ml-serve (:8077) | Shared-secret **bearer token** (model registry) | `ML_SERVICE_TOKEN` on both sides |
| Grafana → Postgres | `sslmode: disable` in-cluster (dev); use `require`/`verify-full` against TLS-enabled Postgres in production | `deploy/grafana/provisioning/datasources/postgres.yml` |
| Go services → Postgres | `sslmode=disable` on the compose DSNs (dev loopback network); production DSNs should use `sslmode=verify-full` | `DATABASE_URL` |

## 1. Edge TLS at the api-gateway

Every `httpsrv`-based Go binary (api-gateway, member-svc) selects its
transport from the environment at startup (`internal/httpsrv/tls.go`):

- `TLS_CERT_FILE` + `TLS_KEY_FILE` **both set** → HTTPS with a TLS 1.2
  minimum (`ListenAndServeTLS`).
- **Either unset** → plaintext HTTP with a loud startup warning
  (`WARNING: ... serving PLAINTEXT HTTP (dev only ...)`). This fallback
  exists so local dev keeps working; it is never acceptable in production.

Local dev pair (self-signed, SANs `localhost`, `*.localhost`,
`host.docker.internal`, `gateway`, `127.0.0.1`, 825 days):

```sh
scripts/gen-dev-certs.sh            # writes deploy/dev-certs/ (gitignored)
export TLS_CERT_FILE=deploy/dev-certs/dev-cert.pem
export TLS_KEY_FILE=deploy/dev-certs/dev-key.pem
```

`deploy/dev-certs/` and `*.key` are git-ignored — **never commit a private
key, dev or otherwise.**

### Production: Kubernetes

`deploy/k8s/ingress.yaml` terminates public TLS at the Ingress with a
cert-manager-minted Secret (`pfaengine-tls`):

1. Create the `ClusterIssuer` (`letsencrypt-prod`, or the internal CA) —
   the manifest annotation is a placeholder until then.
2. cert-manager issues/renews the cert (Let's Encrypt, HTTP-01) and stores
   it in the `pfaengine-tls` Secret; renewal is automatic at ~2/3 of the
   lifetime.
3. For defence in depth the gateway pod can *also* mount the same Secret
   and serve TLS itself (`TLS_CERT_FILE`/`TLS_KEY_FILE` pointing at the
   mounted `tls.crt`/`tls.key`), so the hop Ingress→gateway is encrypted
   too. WireGuard (below) already encrypts it at the node layer.

**NLB option (EKS):** terminate TLS at an NLB/ALB with an ACM-issued cert
(`ingressClassName: alb` or a `service.beta.kubernetes.io/aws-load-balancer-*`
annotated Service) and forward to the gateway over the WireGuard-encrypted
pod network. ACM handles renewal.

## 2. East-west traffic (in-cluster)

Service-to-service HTTP is plaintext at the app layer but encrypted on the
wire by **Cilium WireGuard transparent encryption**, already enabled in
`deploy/k8s/cilium/values.yaml`:

```yaml
encryption:
  enabled: true
  type: wireguard
```

Combined with the default-deny `NetworkPolicies`
(`deploy/k8s/cilium/network-policies.yaml`), pod-to-pod member PII is
encrypted between nodes and unreachable from non-whitelisted pods. Hubble
flow logs provide the NDPA 2023 audit evidence for every flow
(docs/CILIUM-EBPF.md).

## 3. Python sidecar authentication (biometric / model registry)

The kyc-service and ml-serve sidecars previously accepted **any** network
client. They now enforce a shared-secret bearer token on every route
except `GET /healthz`:

| Sidecar | Token env | Fail-closed gate |
|---|---|---|
| kyc-service (:8105) — face images, liveness, ID documents | `KYC_SERVICE_TOKEN` | `KYC_AUTH_REQUIRED=true` **or** `ENV=production` with no token → refuses to start |
| ml-serve (:8077) — model registry read/reload, scoring | `ML_SERVICE_TOKEN` | `ML_AUTH_REQUIRED=true` **or** `ENV=production` with no token → refuses to start |

- Token **set** → every non-`/healthz` request must carry
  `Authorization: Bearer <token>` (constant-time comparison); failures get
  `401` with the service's normal JSON error envelope.
- Token **unset** → dev mode: the sidecar starts with a loud
  `UNAUTHENTICATED (dev mode only)` warning.
- The Go callers send the token automatically: `internal/ekyc` reads
  `KYC_SERVICE_TOKEN` at client construction; `internal/mlscore` reads
  `ML_SERVICE_TOKEN`. Both fail closed on a 401 (manual review / rules
  engine fallback respectively).
- Compose wiring: `KYC_SERVICE_TOKEN` must be set on **member-svc and
  kyc-service**, `ML_SERVICE_TOKEN` on **member-svc and ml-serve** (via
  `.env`, `${VAR:?...}` interpolation like `STORAGE_SVC_TOKEN`).
- Sidecars should stay cluster-only (no host port publish) in production;
  the compose `ports:` mappings are for local dev.

## 4. Grafana → Postgres

`deploy/grafana/provisioning/datasources/postgres.yml` uses
`sslmode: disable` for the in-cluster analytics replica (acceptable behind
WireGuard). Against a TLS-enabled Postgres (RDS, CloudSQL), switch to
`sslmode: require` (or `verify-full` with `sslrootcert`) — the dashboards
are unaffected.

## 5. Certificate rotation runbook

**cert-manager (production):** nothing to do — cert-manager renews the
`pfaengine-tls` Secret automatically; the Ingress controller reloads it.
Verify after renewal:

```sh
kubectl get certificate -n pfaengine
echo | openssl s_client -connect api.pfaengine.example.com:443 -servername api.pfaengine.example.com 2>/dev/null | openssl x509 -noout -dates
```

**Dev/self-signed pair:**

```sh
rm deploy/dev-certs/dev-cert.pem deploy/dev-certs/dev-key.pem
scripts/gen-dev-certs.sh        # overwrite guard requires the delete
# restart the gateway (compose: docker compose up -d --force-recreate api-gateway)
```

**Mounted-secret rotation (gateway serves TLS itself):** update the Secret,
then roll the deployment (`kubectl rollout restart deploy/api-gateway -n
pfaengine`). The server reads the cert once at startup.

## 6. Verification checklist

```sh
# Go: TLS helper unit tests (env parsing + real TLS round-trip)
go test ./internal/httpsrv/ -run TLS -v

# Sidecar auth matrices
python -m unittest discover -s ml/kyc_service/tests
PYTHONPATH=ml python -m unittest ml.tests.test_serve_auth

# Cert generation
bash -n scripts/gen-dev-certs.sh && scripts/gen-dev-certs.sh /tmp/devcerts

# Live probe against a TLS gateway
curl --cacert deploy/dev-certs/dev-cert.pem https://localhost:8080/healthz
# Wrong/missing sidecar token → 401
curl -i -X POST http://localhost:8105/extract -d '{}'
curl -i -X POST http://localhost:8077/reload -d '{}'
```
