"""Deterministic feature encoding shared by training and serving.

IMPORTANT: encode_tabular must be pure and versioned —
training and inference MUST produce identical vectors for identical
input. feature_version_hash() therefore hashes the ENCODER SOURCE
(plus the declared dims), so any change to the encoding logic bumps the
recorded feature version automatically.

APPEND-ONLY CONTRACT (Wave 20): tabular indices 0..19 are FROZEN —
their computation must never change. New features are appended at the
end (indices 20+). The continuous-training promotion gate scores an
older champion on a PREFIX view of a newer feature window
(continuous._champion_window_scores), which is only valid while this
contract holds.

Tabular layout (TABULAR_DIM = 33):
  idx 0   log1p(amount) / 12
  idx 1   amount / mean(history amounts), capped /10
  idx 2   dormancy: days since last txn, capped at 365, /365
  idx 3   velocity: txns in the trailing 60 minutes, /8
  idx 4   novel device (0/1)
  idx 5   novel state (0/1)
  idx 6   minute_of_day / 1440
  idx 7   day % 30 / 30 (salary-cycle phase)
  idx 8   len(history) / 100
  idx 9   log1p(mean history amount) / 12
  idx 10-14  channel one-hot (CHANNELS)
  idx 15-19  kind one-hot (KINDS)
  ---- Wave 20 dormancy-shape features (A1 vs H2c separation) ----
  idx 20  days since last CONTRIBUTION at scoring time, capped /365
  idx 21  contribution regularity: coefficient of variation of
          inter-contribution gaps before the strike, capped /2
          (0.0 when fewer than 2 gaps — insufficient history)
  idx 22  dormancy-depth x amount interaction: idx2 * min(idx1-raw/10, 1)
  idx 23  prior-max vs current amount ratio:
          min(max prior amount / amount, 1); 1.0 for zero-amount txns
          with prior history, 0.0 when no prior amount history
  idx 24  channel consistency: 1.0 iff the txn channel appears anywhere
          in the member's prior channels
  idx 25  beneficiary-change proximity: days since the most recent
          beneficiary_change event, capped at 90, /90 (1.0 = none/far)
  idx 26  account age at strike: days since first observed txn,
          capped at 720, /720 (0.0 = no history)
  ---- Wave 21 burst-shape features (A2 throttle-evasion / A3 geo-jump
  robustness; see docs/ML-A2-A4-EVASION.md) ----
  idx 27  velocity over a trailing 24h window (cross-day), capped /12.
          The 60-minute velocity at idx 3 is evaded by pushing the txn
          one day out (adversarial.mut_throttle); a trailing-24h count
          still sees yesterday's burst.
  idx 28  channel diversity within the trailing 24h window including
          the current txn, capped /3 (velocity rings hop channels).
  idx 29  device diversity within the trailing 24h window including the
          current txn, capped /2 (rings cycle handsets/SIMs).
  idx 30  rapid cross-state movement: 1.0 iff any history txn within
          the trailing 360 minutes is in a different state
          (impossible-travel proxy for A3).
  ---- Wave 24 device-familiarity features (A5 vs H9 separation; see
  docs/ML-A5-H9.md) ----
  idx 31  device tenure: days since the current device first appears
          in the member's history, capped /180 (0.0 = novel device OR
          device first seen today). A5-on-own-device takeovers strike
          from a handset with months of tenure; H9/H6 hard negatives
          are always on a device first seen the same day.
  idx 32  familiar-device recent beneficiary change: 1.0 iff the txn
          device was first seen BEFORE today AND a beneficiary_change
          sits within the trailing 1440 minutes. The A5 own-device
          takeover signature (credential-stuffing on the victim's
          recognised handset). H9 misfires are excluded by the
          same-day rule: H9's "new" device is first seen by its own
          same-day beneficiary_change, so it never counts as familiar.

No-leakage: every feature is a pure function of (txn, history) — the
data available at scoring time. is_fraud / archetype / hn_kind are
ground-truth metadata and are NEVER read here.
"""
from __future__ import annotations

import hashlib
import inspect
import json
import math
from typing import Iterable

import numpy as np

FEATURE_VERSION = 4
CHANNELS = ["ussd", "mobile", "web", "branch", "agent"]
KINDS = ["contribution", "withdrawal", "transfer", "inquiry", "beneficiary_change"]
TABULAR_DIM = 33
SEQ_LEN = 16
SEQ_DIM = 8


def _one_hot(value: str, vocab: list[str]) -> list[float]:
    out = [0.0] * len(vocab)
    if value in vocab:
        out[vocab.index(value)] = 1.0
    return out


def encode_tabular(txn: dict, history: list[dict]) -> np.ndarray:
    """TABULAR_DIM-dim tabular vector for one transaction given the
    member's history.

    history: prior transactions (same member), oldest first.
    Indices 0..19 are frozen (see module docstring); Wave 20 features
    live at indices 20..26, Wave 21 burst-shape features at 27..30 and
    Wave 24 device-familiarity features at 31..32 — all computed only
    from (txn, history), everything available at inference time.
    """
    amount = txn["amount_kobo"] / 100.0  # naira
    hist_amts = [h["amount_kobo"] / 100.0 for h in history if h["amount_kobo"] > 0]
    avg = float(np.mean(hist_amts)) if hist_amts else 0.0
    std = float(np.std(hist_amts)) if len(hist_amts) > 1 else 1.0
    ratio = amount / avg if avg > 0 else (10.0 if amount > 0 else 0.0)
    days_since = txn["day"] - history[-1]["day"] if history else 999
    dormancy = min(days_since, 365) / 365.0
    # velocity: txns in last 60 "minutes" of the same day
    vel = sum(1 for h in history
              if h["day"] == txn["day"]
              and 0 <= txn["minute_of_day"] - h["minute_of_day"] <= 60)
    # device novelty
    seen_devices = {h["device_id"] for h in history}
    novel_dev = 1.0 if txn["device_id"] not in seen_devices else 0.0
    # state novelty
    seen_states = {h["state"] for h in history}
    novel_state = 1.0 if txn["state"] not in seen_states and history else 0.0

    # ---- Wave 20: dormancy-shape features (A1 dormant-then-large vs
    # H2c legit retiree drain separation). All pure in (txn, history).
    contribs = [h for h in history if h.get("kind") == "contribution"]
    # 20: days since the last contribution at scoring time. A1 strikes
    # after months of silence; H2c retirees also gap, so this is a
    # depth measure, not a discriminator on its own.
    days_since_contrib = txn["day"] - contribs[-1]["day"] if contribs else 999
    f_days_contrib = min(days_since_contrib, 365) / 365.0
    # 21: contribution regularity (coefficient of variation of
    # inter-contribution gaps). Salaried remittances are near-monthly
    # (low CV); A1 victims show irregular cadence before the dormancy.
    gaps = [b["day"] - a["day"] for a, b in zip(contribs, contribs[1:])]
    if len(gaps) >= 2:
        mu = float(np.mean(gaps))
        cv = float(np.std(gaps)) / mu if mu > 0 else 0.0
        f_contrib_cv = min(cv, 2.0) / 2.0
    else:
        f_contrib_cv = 0.0  # insufficient history: neutral-low
    # 22: dormancy-depth x amount interaction (deep dormancy AND a
    # large-vs-history amount is the A1 strike shape; either alone is
    # common in legit reactivations).
    f_dorm_amt = dormancy * min(ratio / 10.0, 1.0)
    # 23: prior-max vs current amount ratio. A1 drains in ONE event far
    # above any prior txn (ratio ~0); H2c staged drains have a prior
    # draw of similar size (ratio -> 1 on later draws).
    prior_max = max(hist_amts) if hist_amts else 0.0
    if amount > 0:
        f_prior_max = min(prior_max / amount, 1.0) if prior_max > 0 else 0.0
    else:
        f_prior_max = 1.0 if prior_max > 0 else 0.0
    # 24: channel consistency with the member's own history. A1 strikes
    # flip to a channel the member never used; H2c retirees transact on
    # familiar channels.
    seen_channels = {h.get("channel") for h in history}
    f_channel_consist = 1.0 if (history
                                and txn.get("channel") in seen_channels) \
        else 0.0
    # 25: beneficiary-change proximity: days since the most recent
    # beneficiary_change event (capped at 90; 1.0 = none in history).
    # A beneficiary/nominee edit days before a large withdrawal is part
    # of the takeover shape.
    bc_days = [h["day"] for h in history
               if h.get("kind") == "beneficiary_change"]
    f_bc_prox = (min(txn["day"] - bc_days[-1], 90) / 90.0) if bc_days else 1.0
    # 26: account age at strike (days since first observed txn).
    f_acct_age = (min(txn["day"] - history[0]["day"], 720) / 720.0) \
        if history else 0.0

    # ---- Wave 21: burst-shape features. A2's documented evasion
    # regression is the throttle attack (push the txn +1 day so the
    # 60-minute velocity window at idx 3 zeroes out); the generator's
    # A2 was also single-channel/single-device, so "mobile-channel
    # burst from the member's own phone" was the ONLY learned A2
    # surface. These features widen that surface: a trailing-24h
    # window the +1-day throttle cannot escape, and channel/device
    # diversity inside the burst. A3 gets an impossible-travel proxy
    # that does not depend on the novel-state flag alone.
    def _within_min(h, minutes: int) -> bool:
        dt = ((txn["day"] - h["day"]) * 1440
              + txn["minute_of_day"] - h["minute_of_day"])
        return 0 <= dt <= minutes

    win24 = [h for h in history if _within_min(h, 1440)]
    # 27: trailing-24h velocity (cross-day), capped /12.
    f_vel_24h = min(len(win24), 12) / 12.0
    # 28: channel diversity inside the 24h window, incl. current txn.
    f_chan_div = min(len({h.get("channel") for h in win24}
                       | {txn.get("channel")}), 3) / 3.0
    # 29: device diversity inside the 24h window, incl. current txn.
    f_dev_div = min(len({h.get("device_id") for h in win24}
                      | {txn.get("device_id")}), 2) / 2.0
    # 30: rapid cross-state movement (impossible travel proxy): any
    # history txn within the trailing 6h in a different state.
    f_state_move = 1.0 if any(h.get("state") != txn.get("state")
                              and _within_min(h, 360)
                              for h in history) else 0.0

    # ---- Wave 24: device-familiarity features (A5 vs H9; see
    # docs/ML-A5-H9.md). Diagnosis: A5 and its hard negative H9 are
    # the SAME (beneficiary_change -> withdrawal within the hour, web,
    # same device) except (a) 40% of A5 episodes run on the victim's
    # OWN long-tenured device while H9 is always on a device first
    # seen that day, and (b) A5 ring devices are shared across victim
    # members — cross-member context only the GNN tower can see.
    # These features express (a) honestly; (b) stays graph-side.
    # 31: device tenure in days (capped /180). 0.0 when the device is
    # novel OR first seen today — so H9's same-day "new" device and
    # A5's ring devices both score 0.
    dev_days = [h["day"] for h in history
                if h["device_id"] == txn["device_id"]]
    first_dev_day = min(dev_days) if dev_days else None
    f_dev_tenure = (min(txn["day"] - first_dev_day, 180) / 180.0) \
        if first_dev_day is not None else 0.0
    # 32: familiar-device recent beneficiary change. "Familiar"
    # requires the device to have been seen on a PRIOR day — the
    # same-day rule is what keeps H9 (and H6) at 0 while the
    # A5-on-own-device takeover fires 1 on its withdrawal leg.
    familiar_dev = first_dev_day is not None and first_dev_day < txn["day"]
    recent_bc = any(h.get("kind") == "beneficiary_change"
                    and _within_min(h, 1440) for h in history)
    f_familiar_dev_bc = 1.0 if (familiar_dev and recent_bc) else 0.0

    vec = (
        [math.log1p(amount) / 12.0, ratio / 10.0, dormancy, vel / 8.0,
         novel_dev, novel_state, txn["minute_of_day"] / 1440.0,
         txn["day"] % 30 / 30.0, len(history) / 100.0, math.log1p(avg) / 12.0]
        + _one_hot(txn["channel"], CHANNELS)
        + _one_hot(txn["kind"], KINDS)
        + [f_days_contrib, f_contrib_cv, f_dorm_amt, f_prior_max,
           f_channel_consist, f_bc_prox, f_acct_age,
           f_vel_24h, f_chan_div, f_dev_div, f_state_move,
           f_dev_tenure, f_familiar_dev_bc]
    )
    assert len(vec) == TABULAR_DIM, len(vec)
    return np.asarray(vec, dtype=np.float32)


def encode_sequence(history: list[dict]) -> np.ndarray:
    """(SEQ_LEN, SEQ_DIM) sequence of the last SEQ_LEN prior transactions.

    NOTE: no label-derived features here — is_fraud is ground truth and is
    never available at inference time; including it would leak labels.
    """
    seq = np.zeros((SEQ_LEN, SEQ_DIM), dtype=np.float32)
    tail = history[-SEQ_LEN:]
    amts = [h["amount_kobo"] / 100.0 for h in history if h["amount_kobo"] > 0]
    running_mean = 0.0
    for i, h in enumerate(tail):
        gap = h["day"] - tail[i - 1]["day"] if i > 0 else 0
        amt = h["amount_kobo"] / 100.0
        ratio = min(amt / running_mean, 10.0) / 10.0 if running_mean > 0 else 0.0
        if amt > 0:
            running_mean = (running_mean * i + amt) / (i + 1) if i > 0 else amt
        seq[i] = [
            math.log1p(amt) / 12.0,
            1.0 if h["kind"] == "withdrawal" else 0.0,
            1.0 if h["kind"] == "contribution" else 0.0,
            1.0 if h["kind"] == "transfer" else 0.0,
            min(gap, 60) / 60.0,
            h["minute_of_day"] / 1440.0,
            CHANNELS.index(h["channel"]) / (len(CHANNELS) - 1)
            if h["channel"] in CHANNELS else 0.0,
            ratio,
        ]
    return seq


def feature_version_hash() -> str:
    """Version fingerprint of the encoder. Hashes the actual encoder
    SOURCE (plus declared dims), so any change to encode_tabular /
    encode_sequence automatically produces a new hash — no manual
    bump to forget, and a train-vs-serve skew in deployed code shows
    up as a hash mismatch. Deterministic across calls and processes
    for identical source."""
    src = json.dumps({"v": FEATURE_VERSION, "tab": TABULAR_DIM,
                      "seq": [SEQ_LEN, SEQ_DIM],
                      "tab_src": inspect.getsource(encode_tabular),
                      "seq_src": inspect.getsource(encode_sequence)},
                     sort_keys=True)
    return hashlib.sha256(src.encode()).hexdigest()[:12]


def batch_encode(samples: Iterable[tuple[dict, list[dict]]]):
    tabs, seqs, labels = [], [], []
    for txn, hist in samples:
        tabs.append(encode_tabular(txn, hist))
        seqs.append(encode_sequence(hist))
        labels.append(int(txn.get("is_fraud", 0)))
    return (np.stack(tabs), np.stack(seqs),
            np.asarray(labels, dtype=np.int64))
