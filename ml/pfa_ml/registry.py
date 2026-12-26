"""Model registry: file-based registry under ml/models/registry.json is the
source of truth; when MLFLOW_TRACKING_URI is set and mlflow is importable
(start a server with `mlflow server --port 5050` or via docker-compose),
every register/promote is ALSO mirrored to the MLflow tracking server as a
run (params + numeric metrics + JSON artifacts + stage tags) under the
MLFLOW_EXPERIMENT_NAME experiment (default "pfa-ml"). Tracking is strictly
best-effort: any MLflow error is logged and the file registry carries on —
a tracking outage can never break registration or promotion.

Semantics either way:
  register(name, artifact_path, metrics, meta) -> version
  promote(name, version, stage)                -> champion/challenger
  champion(name)                               -> latest promoted artifact
Champion/challenger slots drive A/B serving; a challenger must beat the
champion on validation AUC before promotion (enforced by continuous.py).
"""
from __future__ import annotations

import json
import os
import shutil
import time
from pathlib import Path

DEFAULT_ROOT = Path(__file__).resolve().parent.parent / "models"


class Registry:
    def __init__(self, root: str | Path | None = None):
        # MODEL_DIR is the docker-compose contract name; ML_REGISTRY_ROOT
        # is the historical one. Both point at the versioned artifact root.
        env_root = os.getenv("ML_REGISTRY_ROOT") or os.getenv("MODEL_DIR")
        self.root = Path(root or env_root or DEFAULT_ROOT)
        self.root.mkdir(parents=True, exist_ok=True)
        self.idx_p = self.root / "registry.json"
        self.mlflow = None
        self._mlf = None  # imported mlflow module, or None when disabled
        if os.getenv("MLFLOW_TRACKING_URI"):
            try:
                import mlflow
                mlflow.set_tracking_uri(os.environ["MLFLOW_TRACKING_URI"])
                self._mlf = mlflow
                self.mlflow = os.environ["MLFLOW_TRACKING_URI"]
            except ImportError:
                pass
        if not self.idx_p.exists():
            self.idx_p.write_text(json.dumps({"models": {}}, indent=2))

    def _load(self) -> dict:
        return json.loads(self.idx_p.read_text())

    def _save(self, idx: dict) -> None:
        self.idx_p.write_text(json.dumps(idx, indent=2))

    def register(self, name: str, artifact_path: str | Path,
                 metrics: dict, meta: dict | None = None) -> int:
        idx = self._load()
        entry = idx["models"].setdefault(name, {"versions": [], "stages": {}})
        version = len(entry["versions"]) + 1
        dest = self.root / name / f"v{version}"
        dest.mkdir(parents=True, exist_ok=True)
        for f in Path(artifact_path).glob("*"):
            shutil.copy2(f, dest / f.name)
        rec = {"version": version, "path": str(dest),
               "metrics": metrics, "meta": meta or {},
               "registered_at": int(time.time()),
               "tracking": self.mlflow or "file"}
        run_id = self._track_register(name, version, dest, metrics,
                                      meta or {})
        if run_id:
            rec["mlflow_run_id"] = run_id
        entry["versions"].append(rec)
        self._save(idx)
        return version

    @staticmethod
    def _flat_metrics(d: dict, prefix: str = "") -> dict:
        """Numeric leaves only, dotted one level deep — MLflow metrics
        must be scalars (nested dicts/strings go to JSON artifacts)."""
        out: dict = {}
        for k, v in d.items():
            key = f"{prefix}{k}"
            if isinstance(v, bool):
                continue
            if isinstance(v, (int, float)):
                out[key] = float(v)
            elif isinstance(v, dict):
                out.update(Registry._flat_metrics(v, key + "."))
        return out

    def _track_register(self, name: str, version: int, dest: Path,
                        metrics: dict, meta: dict) -> str | None:
        """Mirror the registration to MLflow as a run. Best-effort: any
        failure is logged and returns None — never breaks the cycle."""
        if self._mlf is None:
            return None
        try:
            mlf = self._mlf
            mlf.set_experiment(os.getenv("MLFLOW_EXPERIMENT_NAME", "pfa-ml"))
            with mlf.start_run(run_name=f"{name}-v{version}") as run:
                params = {"model_name": name, "version": str(version),
                          "artifact_path": str(dest)}
                params.update({f"meta.{k}": str(v) for k, v in meta.items()
                               if isinstance(v, (str, int, float))})
                mlf.log_params(params)
                flat = self._flat_metrics(metrics)
                if flat:
                    mlf.log_metrics(flat)
                # full payloads (incl. nested/string entries) as artifacts
                mlf.log_dict({"model_name": name, "version": version,
                              "metrics": metrics, "meta": meta},
                             "registry_record.json")
                for f in sorted(Path(dest).glob("*.json")):
                    mlf.log_artifact(str(f))
                return run.info.run_id
        except Exception as e:
            print(f"[registry] mlflow tracking skipped: {e}", flush=True)
            return None

    def _track_promote(self, name: str, version: int, stage: str) -> None:
        """Tag the version's MLflow run with its stage. Best-effort."""
        if self._mlf is None:
            return
        try:
            rec = self._load()["models"][name]["versions"][version - 1]
            run_id = rec.get("mlflow_run_id")
            if run_id:
                from mlflow.tracking import MlflowClient
                MlflowClient().set_tag(run_id, "stage", stage)
        except Exception as e:
            print(f"[registry] mlflow stage tag skipped: {e}", flush=True)

    def promote(self, name: str, version: int, stage: str) -> None:
        assert stage in ("champion", "challenger", "archived")
        idx = self._load()
        entry = idx["models"][name]
        assert 1 <= version <= len(entry["versions"])
        entry["stages"][stage] = version
        self._save(idx)
        self._track_promote(name, version, stage)

    def get(self, name: str, stage: str = "champion") -> dict | None:
        entry = self._load()["models"].get(name)
        if not entry:
            return None
        v = entry["stages"].get(stage)
        if v is None:
            return None
        return entry["versions"][v - 1]

    def history(self, name: str) -> list[dict]:
        entry = self._load()["models"].get(name)
        return entry["versions"] if entry else []
