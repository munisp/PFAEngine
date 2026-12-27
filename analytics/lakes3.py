"""Optional S3 write-through mirror for the lake (docs/ANALYTICS.md gap #6).

Mirrors the semantics of internal/blobstore (Go) with PYTHON STDLIB ONLY —
a hand-rolled SigV4 signer over http.client, no boto3/aws-sdk:

  * path-style addressing (endpoint/bucket/key), like blobstore's s3Store,
    so the same client works against MinIO and AWS S3;
  * fail-closed on PARTIAL configuration (an error naming the missing
    variables, never a silently half-configured client);
  * filesystem fallback when LAKE_S3_* are unset (open_lake returns the
    plain LocalLake — the pre-mirror behaviour);
  * fail-SOFT on mirror errors by default (the local lake is the read
    path; mirror failures are logged, never block a run), fail-CLOSED
    when LAKE_S3_REQUIRED=true;
  * atomic-rename semantics mirrored: writes land at <key>.tmp and are
    renamed locally, then PUT to S3 as one atomic object PUT (S3 has no
    rename; a single PUT is the atomic unit, matching blobstore's
    tmp+rename intent) followed by a best-effort cleanup of any stale
    .tmp object.

Reads stay LOCAL: the mirror is a durable write-through copy, not the
read path (DuckDB reads parquet from the local root).

Env (LAKE_ prefix distinguishes the lake mirror from blobstore's S3_*):
  LAKE_S3_BUCKET        (required to enable)
  LAKE_S3_ENDPOINT      host[:port] — scheme optional, stripped
  LAKE_S3_ACCESS_KEY
  LAKE_S3_SECRET_KEY
  LAKE_S3_REGION        default us-east-1
  LAKE_S3_USE_SSL       default true ("false" for plaintext dev MinIO)
  LAKE_S3_PREFIX        optional key prefix under the bucket
  LAKE_S3_REQUIRED      "true" = fail-closed on mirror errors
"""
from __future__ import annotations

import hashlib
import hmac
import http.client
import logging
import os
from datetime import datetime, timezone
from urllib.parse import quote, urlsplit

import lakeio

log = logging.getLogger("analytics.lakes3")

_REQUIRED_ENV = ("LAKE_S3_BUCKET", "LAKE_S3_ENDPOINT",
                 "LAKE_S3_ACCESS_KEY", "LAKE_S3_SECRET_KEY")

_EMPTY_SHA256 = hashlib.sha256(b"").hexdigest()


def _env_bool(env: dict, key: str, default: bool) -> bool:
    v = env.get(key, "").strip()
    if not v:
        return default
    return v.lower() in ("1", "true", "yes", "on")


class Config:
    """Mirror connection settings (all four required vars validated by
    from_env; never construct a half-configured client)."""

    def __init__(self, endpoint: str, bucket: str, access_key: str,
                 secret_key: str, region: str = "us-east-1",
                 use_ssl: bool = True, prefix: str = "",
                 required: bool = False):
        self.endpoint = endpoint
        self.bucket = bucket
        self.access_key = access_key
        self.secret_key = secret_key
        self.region = region
        self.use_ssl = use_ssl
        self.prefix = prefix.strip("/")
        self.required = required


def config_from_env(env: dict | None = None) -> Config | None:
    """Resolve LAKE_S3_* -> Config. None when nothing is configured
    (filesystem fallback); raises on partial configuration (fail-closed,
    mirroring blobstore.FromEnv)."""
    env = os.environ if env is None else env
    vals = {k: env.get(k, "").strip() for k in _REQUIRED_ENV}
    missing = [k for k, v in vals.items() if not v]
    if len(missing) == len(_REQUIRED_ENV):
        return None
    if missing:
        raise RuntimeError(
            "lakes3: partial LAKE_S3_* configuration, missing: "
            + ", ".join(missing))
    endpoint = vals["LAKE_S3_ENDPOINT"]
    # Scheme is optional in the env var; strip it (blobstore keeps the
    # same shape: host[:port], no scheme).
    if "://" in endpoint:
        endpoint = endpoint.split("://", 1)[1]
    return Config(
        endpoint=endpoint.rstrip("/"),
        bucket=vals["LAKE_S3_BUCKET"],
        access_key=vals["LAKE_S3_ACCESS_KEY"],
        secret_key=vals["LAKE_S3_SECRET_KEY"],
        region=env.get("LAKE_S3_REGION", "").strip() or "us-east-1",
        use_ssl=_env_bool(env, "LAKE_S3_USE_SSL", True),
        prefix=env.get("LAKE_S3_PREFIX", ""),
        required=_env_bool(env, "LAKE_S3_REQUIRED", False),
    )


# ---- SigV4 plumbing (stdlib only — mirrors internal/blobstore) ----------

def _hmac_sha256(key: bytes, data: str) -> bytes:
    return hmac.new(key, data.encode("utf-8"), hashlib.sha256).digest()


def _escape(s: str) -> str:
    # RFC 3986 unreserved + '/' (keys keep their path segments).
    return quote(s, safe="/-_.~")


def _amz_dates(t: datetime) -> tuple[str, str]:
    return t.strftime("%Y%m%dT%H%M%SZ"), t.strftime("%Y%m%d")


class S3Client:
    """Minimal S3 REST client with AWS Signature Version 4 (PUT/GET/
    DELETE/LIST). `opener` is injectable for tests — the default uses
    http.client; a fake must have the same signature:
    opener(method, url, headers, body) -> (status, headers, body)."""

    def __init__(self, cfg: Config, opener=None, now=None):
        self.cfg = cfg
        self._opener = opener or self._http_opener
        self._now = now or (lambda: datetime.now(timezone.utc))

    # -- transport --------------------------------------------------------
    @staticmethod
    def _http_opener(method: str, url: str, headers: dict,
                     body: bytes) -> tuple[int, dict, bytes]:
        u = urlsplit(url)
        conn_cls = http.client.HTTPSConnection if u.scheme == "https" \
            else http.client.HTTPConnection
        conn = conn_cls(u.hostname, u.port, timeout=60)
        try:
            path = u.path + ("?" + u.query if u.query else "")
            conn.request(method, path, body=body, headers=headers)
            resp = conn.getresponse()
            data = resp.read()
            return resp.status, dict(resp.getheaders()), data
        finally:
            conn.close()

    # -- signing -----------------------------------------------------------
    def _scope(self, date_stamp: str) -> str:
        return f"{date_stamp}/{self.cfg.region}/s3/aws4_request"

    def _signature(self, t: datetime, canonical: str) -> str:
        amz_date, date_stamp = _amz_dates(t)
        string_to_sign = "\n".join([
            "AWS4-HMAC-SHA256", amz_date, self._scope(date_stamp),
            hashlib.sha256(canonical.encode("utf-8")).hexdigest()])
        k_date = _hmac_sha256(b"AWS4" + self.cfg.secret_key.encode(), date_stamp)
        k_region = _hmac_sha256(k_date, self.cfg.region)
        k_service = _hmac_sha256(k_region, "s3")
        k_signing = _hmac_sha256(k_service, "aws4_request")
        return hmac.new(k_signing, string_to_sign.encode(),
                        hashlib.sha256).hexdigest()

    def _object_url(self, key: str) -> str:
        scheme = "https" if self.cfg.use_ssl else "http"
        return (f"{scheme}://{self.cfg.endpoint}/{self.cfg.bucket}/"
                f"{_escape(key)}")

    def _do(self, method: str, key: str, body: bytes,
            query: str = "") -> tuple[int, dict, bytes]:
        """Signed request. Only host;x-amz-content-sha256;x-amz-date are
        signed (same minimal stable set as blobstore)."""
        t = self._now().astimezone(timezone.utc)
        amz_date, date_stamp = _amz_dates(t)
        payload_hash = hashlib.sha256(body).hexdigest() if body else _EMPTY_SHA256
        url = self._object_url(key)
        host = self.cfg.endpoint
        signed_headers = "host;x-amz-content-sha256;x-amz-date"
        canonical_headers = (f"host:{host}\n"
                             f"x-amz-content-sha256:{payload_hash}\n"
                             f"x-amz-date:{amz_date}\n")
        canonical = "\n".join([
            method, "/" + self.cfg.bucket + "/" + _escape(key), query,
            canonical_headers, signed_headers, payload_hash])
        sig = self._signature(t, canonical)
        headers = {
            "Host": host,
            "X-Amz-Date": amz_date,
            "X-Amz-Content-Sha256": payload_hash,
            "Authorization": (
                f"AWS4-HMAC-SHA256 Credential={self.cfg.access_key}/"
                f"{self._scope(date_stamp)}, SignedHeaders={signed_headers}, "
                f"Signature={sig}"),
        }
        if query:
            url += "?" + query
        return self._opener(method, url, headers, body)

    # -- operations ----------------------------------------------------------
    def put(self, key: str, data: bytes,
            content_type: str = "application/octet-stream") -> None:
        status, _, _ = self._do("PUT", key, data)
        if status // 100 != 2:
            raise RuntimeError(f"lakes3: PutObject {key!r}: status {status}")

    def get(self, key: str) -> bytes:
        status, _, body = self._do("GET", key, b"")
        if status // 100 != 2:
            raise RuntimeError(f"lakes3: GetObject {key!r}: status {status}")
        return body

    def delete(self, key: str) -> None:
        status, _, _ = self._do("DELETE", key, b"")
        # 204 (deleted) and 404 (already gone) are both success for an
        # idempotent mirror cleanup.
        if status // 100 != 2 and status != 404:
            raise RuntimeError(f"lakes3: DeleteObject {key!r}: status {status}")

    def list_keys(self, prefix: str) -> list[str]:
        """Object keys under prefix (ListObjectsV2, single page — mirror
        cleanup is best-effort and lake partitions stay well under the
        1000-object page at current volumes)."""
        q = ("list-type=2&prefix=" + quote(prefix, safe="")
             + "&max-keys=1000")
        status, _, body = self._do("GET", "", b"", query=q)
        if status // 100 != 2:
            raise RuntimeError(f"lakes3: ListObjectsV2: status {status}")
        import re
        return re.findall(r"<Key>([^<]+)</Key>", body.decode("utf-8", "replace"))


class S3MirrorLake(lakeio.LocalLake):
    """Local filesystem lake with a write-through S3 mirror. Every
    mutating operation lands locally first (tmp+rename where applicable),
    then is mirrored to S3; mirror failures follow the fail-soft/
    fail-closed policy of the config. Reads are local (the mirror is a
    durable copy, never the read path)."""

    is_remote = False  # DuckDB still reads parquet from the local root

    def __init__(self, root, client: S3Client):
        super().__init__(root)
        self._client = client

    # -- mirror helpers ------------------------------------------------------
    def _key(self, rel: str) -> str:
        rel = lakeio._check_rel(rel)
        prefix = self._client.cfg.prefix
        return f"{prefix}/{rel}" if prefix else rel

    def _mirror(self, op: str, fn) -> None:
        """Run one best-effort mirror action with the configured failure
        policy: fail-soft (log) unless LAKE_S3_REQUIRED=true."""
        try:
            fn()
        except Exception as exc:  # noqa: BLE001 — policy boundary
            if self._client.cfg.required:
                raise RuntimeError(
                    f"lakes3: mirror {op} failed and "
                    f"LAKE_S3_REQUIRED=true: {exc}") from exc
            log.warning("lakes3: mirror %s failed (fail-soft; local lake "
                        "is intact): %s", op, exc)

    # -- LakeIO contract (write-through) --------------------------------------
    def write_parquet(self, tbl, rel: str, **write_opts) -> None:
        # LocalLake overrides write_parquet with a direct-to-path write
        # that would bypass the mirror; the mirrored path buffers through
        # write_bytes (the base LakeIO behaviour) so the mirror sees every
        # parquet object too.
        import io
        import pyarrow.parquet as pq
        buf = io.BytesIO()
        pq.write_table(tbl, buf, **lakeio.parquet_write_options(**write_opts))
        self.write_bytes(rel, buf.getvalue())

    def write_bytes(self, rel: str, data: bytes) -> None:
        # Atomic-rename semantics mirrored: tmp file + local rename, then
        # one atomic PUT of the final key, then best-effort .tmp cleanup.
        tmp = rel + ".tmp"
        super().write_bytes(tmp, data)
        super().replace(tmp, rel)
        self._mirror("put", lambda: self._client.put(self._key(rel), data))
        self._mirror("cleanup-tmp",
                     lambda: self._client.delete(self._key(tmp)))

    def delete_file(self, rel: str) -> None:
        super().delete_file(rel)
        self._mirror("delete", lambda: self._client.delete(self._key(rel)))

    def remove_dir(self, rel: str) -> None:
        super().remove_dir(rel)
        key_prefix = self._key(rel) + "/"

        def _purge():
            for key in self._client.list_keys(key_prefix):
                self._client.delete(key)
        self._mirror("remove_dir", _purge)

    def replace(self, src_rel: str, dst_rel: str) -> None:
        super().replace(src_rel, dst_rel)

        def _mirror_replace():
            # Read back the local copy (the authoritative read path) and
            # PUT it under the destination key, then drop the source key —
            # the object-store equivalent of rename (copy+delete), exactly
            # like OpenDALLake.replace for backends without rename.
            data = lakeio.LocalLake.read_bytes(self, dst_rel)
            self._client.put(self._key(dst_rel), data)
            self._client.delete(self._key(src_rel))
        self._mirror("replace", _mirror_replace)


def from_env(root, env: dict | None = None) -> lakeio.LakeIO:
    """Wrap a local lake root in the S3 mirror when LAKE_S3_* are set;
    return the plain LocalLake otherwise (unchanged behaviour)."""
    cfg = config_from_env(env)
    if cfg is None:
        return lakeio.LocalLake(root)
    log.info("lake: local FS at %s mirrored write-through to s3://%s/%s "
             "via %s (required=%s)", root, cfg.bucket, cfg.prefix or "",
             cfg.endpoint, cfg.required)
    return S3MirrorLake(root, S3Client(cfg))
