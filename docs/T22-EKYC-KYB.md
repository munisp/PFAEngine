# T22 — Next-generation eKYC / KYB engine

## Stack (all license-clean, commercial-use-safe)

| Component | Choice | License | Role |
|---|---|---|---|
| OCR | PaddleOCR 3.x (PP-OCRv5 mobile) | Apache-2.0 | ID document text extraction |
| Document layout | Docling | MIT | PDF layout/tables parsing |
| VLM (optional) | ollama MiniCPM-V / Qwen2.5-VL via `OLLAMA_URL` | model-dependent | Second-pass field extraction, **always cross-validated against OCR text** — VLM digits are never accepted unless they also appear in the PaddleOCR output |
| Face detection | YuNet (OpenCV Zoo) | Apache-2.0 | Largest-face detection, alignment |
| Face match | SFace 128-d embeddings, cosine ≥ 0.50 | Apache-2.0 | Selfie vs ID portrait |
| Liveness | MiniFASNetV1SE + V2 dual-scale ensemble (Silent-Face-Anti-Spoofing) | Apache-2.0 | Passive anti-spoof, 80×80 crops at scales 2.7/4.0, softmax averaged |

**Deliberately excluded:** insightface `buffalo_l` weights (non-commercial
licence — hard blocker). `FaceOnLive`/`openkyc` repos are commercial bait
or abandoned; the flow design borrows from Ballerine's case-management
orchestration instead (Apache-2.0 concepts, no code).

Weights are vendored in `ml/kyc_service/weights/` (see its README for
provenance + sha). PaddleOCR downloads its own weights on first run.

## Architecture

```
member-pwa / staff ──► member-svc (internal/ekyc)
                          │  verification session state machine:
                          │  DOCUMENT_CAPTURE → DOC_ANALYSIS →
                          │  IDENTITY_CHECK → BIOMETRIC → DECIDED
                          ▼
                    kyc-service sidecar (ml/kyc_service, :8105)
                    /ocr /parse /extract /face/compare /liveness /healthz
                          │
        NIN/BVN cross-check ──► internal/kyc (tokenized, dup detection)
        manual review ────────► casemgmt KYC_REVIEW case (auto-opened)
```

### Fail-closed contract
Every sidecar error, timeout or absence (`KYC_SERVICE_URL` unset) degrades
the session to **MANUAL_REVIEW** — never to auto-approve, and unavailability
flags alone never produce a REJECT. Only negative evidence (liveness fail,
clear face mismatch, sanctions hit) rejects.

### Risk scoring (internal/ekyc)
Points accumulate per flag: `doc_intel_unavailable` 40, `ocr_low_confidence` 25,
`document_expired` 30, `nin_unverified` 50, `bvn_unverified` 20,
`duplicate_identity` 45, `name_mismatch` 30, `dob_mismatch` 25,
`face_borderline` 30, `liveness_borderline` 40, `liveness_fail` / `face_clear_mismatch` 100 (hard reject).
Decision: risk < 25 → AUTO_APPROVE · 25–59 → MANUAL_REVIEW (opens KYC_REVIEW case) · ≥ 60 with negative evidence → REJECT.

Staff override (`POST /ekyc/sessions/{id}/override`) approves/rejects a
manual-review session and resolves the linked case.

## KYB (`internal/kyb`)
- CAC RC validation (`RC` + 5–7 digits, space/case-normalised), TIN (8–13 digits).
- Directors + UBO registry with the **25% beneficial-ownership rule** (no UBO ≥ 25% → manual review; ownership > 100% flagged).
- Every director and UBO is sanctions/PEP-screened via `internal/aml` (Tier 3). Sanction hit → immediate REJECT; PEP → +40.
- Corporate documents required (`missing_corporate_docs` → review).
- Routes: `POST/GET /api/v1/kyb/businesses`, `GET /kyb/businesses/{id}`, `POST /kyb/businesses/{id}/review`.

## Deployment
`deploy/kyc-service.Dockerfile` + `kyc-service` service in
`deploy/docker-compose.yml` (member-svc gets `KYC_SERVICE_URL=http://kyc-service:8105`,
sidecar gets optional `OLLAMA_URL` for the VLM pass).

## UI
- member-pwa **KYC Center** (`Kyc.tsx`): 4-step wizard (document → identity → selfie → decision) + my-documents.
- staff-portal **KYC / KYB ops** (`KycOps.tsx`): sidecar health banner with per-model badges, session queue with risk scores + history timeline, approve/reject overrides; KYB submit + review queue.

## Tests
- `internal/ekyc` — 7 tests: happy-path auto-approve, fail-closed manual review, spoof reject, face-mismatch reject, duplicate-identity routing + case, override resolving case, state-machine enforcement, name fuzzy match.
- `internal/kyb` — 7 tests: verified path, RC/TIN validation, UBO 25% rule → case, sanctions reject, review resolving case, >100% ownership.
- `cmd/member-svc/regulatory_test.go` — e2e over HTTP incl. fail-closed eKYC flow and KYB flow.
- `ml/kyc_service/tests/test_extract.py` — 11 unittest cases for regex extraction + date normalisation (no heavy deps).

## Honest caveats
- Passive liveness (MiniFASNet) defeats print/replay attacks but is **weak against 3D masks and deepfakes** — for high-assurance flows (large withdrawals) pair with the existing challenge-response liveness in `internal/kyc`.
- OCR quality on laminated NIN slips under poor lighting varies; low confidence routes to manual review by design.
- Session snapshots persist via `AttachSink` write-through persistence, with restore covered by `internal/ekyc/persist_test.go` / `internal/kyb/persist_test.go` (incl. sequence continuation after restore); challenge-response state remains deliberately in-memory per docs/LIVENESS.md.
- VLM pass requires an operator to pull the model into ollama (`ollama pull minicpm-v`); without `OLLAMA_URL` the sidecar runs regex-only, which is the supported baseline.

## Wave 30 live evidence (sidecar actually executed end-to-end)

Date: 2026-12-27. Environment: Python 3.12, CPU-only, 4 GB RAM, no GPU, no
docker. Full request/response/timing transcript:
`ml/kyc_service/docs-live-transcript.txt`. Repro:
`ml/kyc_service/scripts/live_run.py` + `scripts/face_semantics.py`;
fixtures: `ml/kyc_service/tests/fixtures/gen_fixtures.py` (deterministic).

What ran LIVE (first time PaddleOCR/Docling ever executed in this repo):

- **PaddleOCR 3.8.0 / paddlepaddle 3.3.0** (PP-OCRv6 medium det+rec, models
  auto-downloaded to `~/.paddlex`): two synthetic NIN-slip PNGs with
  different data → both 11-digit NINs extracted exactly
  (`12345678901`, `80912746352`), avg recognition confidence 0.9991 /
  0.9987. Cold call (model load + first inference) 17.3 s; warm inference
  ~10.0 s (4 GB RAM box, default threads). **Bug found & fixed in
  `app.py`**: paddle 3.3.0's oneDNN PIR converter crashes
  (`ConvertPirAttribute2RuntimeAttribute … ArrayAttribute<Double>`) with
  the default `enable_mkldnn=True`; sidecar now passes
  `enable_mkldnn=False` — proven green live.
- **Docling 2.159.2** (torch 2.16.0+cpu): 2-page reportlab-generated
  CAC-incorporation PDF → markdown with the shareholders **table intact**
  (`ADULAWO KIKELOMO GRACE … 400,000 … 40.0`), RC number `RC 1782345`, and
  page-2 markers all present. Cold convert 98.5 s (includes one-time model
  download); warm convert 3.26 s.
- **`/extract`** over the live OCR output: `document_number`, ISO
  `date_of_birth=1992-01-05`, name and expiry all correct.
- **VLM cross-validation proven** (`tests/test_vlm_stub.py`): stub ollama
  server returns a NIN with one deliberately wrong digit; extraction keeps
  the OCR-backed NIN and rejects the VLM-only digit (positive path also
  tested: a VLM value IS adopted only when it appears in the OCR text).
- **Face models** (YuNet/SFace/MiniFASNet ONNX, committed weights):
  YuNet finds 0 faces on all synthetic fixtures (asserted; texture frame
  included — honest negative). SFace same-image-twice cosine = 1.000000
  (asserted); vs horizontal flip = 0.918, vs noise = 0.035, vs blank =
  0.708 — reported as-is, no match claims on synthetic data. MiniFASNet
  ensemble on blank/noise/texture frames all classify "spoof"
  (probs ≈ [0.03, 0.02, 0.95]) — out-of-distribution numbers only; **spoof
  detection is NOT proven by synthetic frames** and needs real attack media
  as an ops acceptance test. SFace feature ~12–41 ms; MiniFASNet ensemble
  ~3.5–16.5 ms per frame; YuNet detect ~4–38 ms.
- Auth: 401 without bearer token verified live; sidecar started with
  `KYC_SERVICE_TOKEN` set.

Honest remaining caveats:
- Fixtures are clean synthetic renders; real laminated NIN-slip photos
  (glare, print fade, camera skew) will score lower — low confidence still
  routes to manual review by design.
- Warm PaddleOCR inference (~10 s/page) is on a constrained 4 GB CPU box;
  production sizing should re-measure.
- VLM model pull (`ollama pull minicpm-v`) and real-spoof validation remain
  ops tasks; regex-only extraction is the supported baseline.
- Heavy Python deps are not in the repo: toolchain tarball
  `/mnt/agents/toolchains/kyclib.tar.gz` (+ model caches
  `kycmodels.tar.gz`) — see `/mnt/agents/toolchains/kyclib.README.txt`.
