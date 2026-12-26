# MLflow tracking integration — verified live

`docker-compose.yml` sets `MLFLOW_TRACKING_URI=http://mlflow:5050` for the ML
services. Before this change the only thing the code did with that variable
was string-tag registry records (`"tracking": <uri>`) — `pfa_ml.registry`
imported mlflow but never called a single mlflow API. That gap is now closed:
`Registry.register()` / `Registry.promote()` mirror every registration and
stage transition to the tracking server as MLflow runs, best-effort.

## What was verified live (2026-12-26, sandbox)

Server: `mlflow server --backend-store-uri sqlite:////tmp/mlflow.db
--default-artifact-root /tmp/mlartifacts --host 127.0.0.1 --port 5050`,
**mlflow 3.19.0** (`GET /version` → `3.19.0`, `GET /health` → `OK`).

1. **Registry smoke test** — `Registry(root=...)` with
   `MLFLOW_TRACKING_URI=http://127.0.0.1:5050`; `register()` +
   `promote("champion")` produced run `smoke-model-v1`
   (`aa7fa93cc2154c039b4626868c1b9b6f`) in experiment `pfa-ml` (id `1`).
   `GET /api/2.0/mlflow/runs/get` showed metrics (`auc=0.95`,
   nested `nested.a=1.0` flattened), params (`model_name`, `version`,
   `artifact_path`, `meta.*`), tag `stage=champion`, and artifacts
   `meta.json` + `registry_record.json` — confirmed on disk under
   `/tmp/mlartifacts/1/<run_id>/artifacts` and retrievable via
   `GET /get-artifact?path=registry_record.json&run_id=...`.
2. **Real continuous-training cycle** — `python3 -m pfa_ml.continuous
   --once --epochs 2` (synthetic data path, `ML_REGISTRY_ROOT=/tmp/pfa-ct-models`)
   trained FraudFusion, passed the poison guard, registered `fraudfusion v1`
   and promoted it to champion. Run `fraudfusion-v1`
   (`0c18a49396574c889eefd93875522ba7`) shows the full champion metric set
   server-side: `fusion_val_auc=0.9525`, `gnn_val_auc=0.5428`,
   `mcmc_threshold=0.0858`, `cost_threshold=0.0001`,
   `chosen_threshold=0.0858`, `precision=0.2733`, `recall=0.7709`,
   per-archetype recall (`per_archetype_recall.A1..A5`),
   `min_archetype_recall=0.4286`, `train_seconds=95.5`; params
   `meta.data_source=synthetic`, dataset hash, artifact path; tag
   `stage=champion`.
3. **Fail-soft proven** — with `MLFLOW_TRACKING_URI` set but (a) mlflow not
   importable or (b) the server unreachable (`http://127.0.0.1:5999`),
   `register()` still succeeds, prints `[registry] mlflow tracking
   skipped: ...`, and the file registry remains the source of truth.

## How it works now

`ml/pfa_ml/registry.py`:

- `MLFLOW_TRACKING_URI` set + `import mlflow` succeeds → tracking enabled
  (otherwise silently file-only, same as before).
- `register()` → one MLflow run `fraudfusion-v<N>` in experiment
  `MLFLOW_EXPERIMENT_NAME` (default `pfa-ml`): numeric leaves of the metrics
  dict as MLflow metrics (nested dicts flattened one level, e.g.
  `per_archetype_recall.A1.recall`), model name/version/artifact path/meta
  as params, the full metrics+meta payload as `registry_record.json`, and the
  version's `meta.json` as a run artifact. The run ID is stored in
  `registry.json` as `mlflow_run_id`.
- `promote()` → sets the `stage` tag (`champion`/`challenger`/`archived`)
  on that version's run.
- Every tracking call is wrapped: any exception is logged and registration /
  promotion still succeeds. No hard mlflow dependency at import time.

## Reproduce

```bash
pip3 install --target /tmp/pylib-mlflow mlflow
PYTHONPATH=/tmp/pylib-mlflow nohup python3 -m mlflow server \
  --backend-store-uri sqlite:////tmp/mlflow.db \
  --default-artifact-root /tmp/mlartifacts --host 127.0.0.1 --port 5050 \
  > /tmp/mlflow.log 2>&1 &

cd ml
PYTHONPATH=$PWD:/tmp/pylib-mlflow:<toolchains pylib> \
MLFLOW_TRACKING_URI=http://127.0.0.1:5050 \
ML_REGISTRY_ROOT=/tmp/pfa-ct-models \
python3 -m pfa_ml.continuous --once --epochs 2 --work /tmp/pfa-ct-work

# verify server-side
curl -s http://127.0.0.1:5050/api/2.0/mlflow/experiments/search \
  -H 'Content-Type: application/json' -d '{}'
curl -s http://127.0.0.1:5050/api/2.0/mlflow/runs/search \
  -H 'Content-Type: application/json' -d '{"experiment_ids":["1"]}'
```

In compose the same code path runs against `http://mlflow:5050` with no code
change — only the env var differs.

## Remaining gaps (honest)

- **Compose service never run in-sandbox**: no docker daemon here, so the
  `mlflow` compose service itself was not booted; the wire protocol,
  env-var contract and client code path are what was proven.
- Tracking mirrors the file registry; MLflow is not (yet) the source of
  truth for champion/challenger slots — serving still reads
  `models/registry.json`. The run↔version link is stored as
  `mlflow_run_id`, so a future MLflow-model-registry migration can replay
  it.
- MLflow runs log the version's JSON artifacts (`meta.json`,
  `registry_record.json`), not the multi-MB `fraudfusion.pt` weights —
  weights stay in the versioned artifact dir referenced by the
  `artifact_path` param.
