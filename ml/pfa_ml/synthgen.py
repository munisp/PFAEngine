"""Realistic Nigerian pension-fund synthetic data generator.

Distributions are shaped from public-domain knowledge of the Nigerian CPS:
  - Contributions: employer 10% + employee 8% of (basic+housing+transport),
    remitted 1-7 days after month end (PRA 2014 s.11 penalises lateness).
  - Salary bands skewed to Lagos/Abuja/Rivers; informal-sector micro-pension
    contributions are small and irregular.
  - Fraud archetypes calibrated to common PFA fraud patterns:
      A1 dormant-then-large (long-inactive RSA suddenly moved)
      A2 velocity spike (many transactions in minutes; Wave 21:
         channel-hopping, device-cycling burst)
      A3 geo-jump (logins from distant states within an hour; Wave 21:
         variable gap/channel, sometimes a fresh ring device)
      A4 agent bust-out (field agent farms many new RSAs then drains;
         Wave 21: variable time/amount, sometimes off-agent-channel)
      A5 account takeover (channel flip + beneficiary change + withdrawal)
  - Hard negatives (H1-H5): LEGIT patterns that resemble fraud (salary-day
    bulk remittances, dormant-then-small reactivation, family device
    sharing, agent enrolment farming, near-threshold top-ups). They keep
    label 0 and force honest model separation instead of a vacuous 1.0 AUC.

Labels are ground truth for training. Amounts are integer kobo throughout.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import random
from dataclasses import dataclass, field, asdict
from pathlib import Path

NG_STATES = [
    "LA", "FC", "RI", "OY", "KN", "KD", "EN", "AN", "DE", "ED",
    "OG", "OS", "KW", "AB", "IM", "PL", "BY", "CR", "AK", "BO",
    "NI", "SO", "ZA", "KT", "JG", "YO", "TR", "AD", "GM", "NS",
    "EB", "EK", "ON", "BE", "KO", "BA",
]
STATE_GEO = {  # rough (lat, lon) for geo-jump distance
    "LA": (6.5, 3.4), "FC": (9.1, 7.5), "RI": (4.8, 7.0), "OY": (7.4, 3.9),
    "KN": (12.0, 8.5), "KD": (10.5, 7.4), "EN": (6.5, 7.5), "AN": (6.2, 7.0),
    "DE": (5.9, 5.7), "ED": (6.3, 5.6), "OG": (7.2, 3.4), "OS": (7.6, 4.6),
    "KW": (8.5, 4.5), "AB": (5.5, 7.5), "IM": (5.5, 7.0), "PL": (9.2, 9.5),
    "BY": (4.9, 6.3), "CR": (5.0, 8.3), "AK": (5.0, 7.9), "BO": (11.8, 13.2),
    "NI": (9.6, 6.6), "SO": (13.0, 5.2), "ZA": (12.2, 6.7), "KT": (12.9, 7.6),
    "JG": (11.7, 9.3), "YO": (12.3, 11.4), "TR": (7.9, 11.3), "AD": (9.2, 12.5),
    "GM": (10.3, 11.2), "NS": (8.5, 8.3), "EB": (6.3, 8.1), "EK": (7.7, 5.3),
    "ON": (7.5, 4.6), "BE": (7.3, 8.5), "KO": (7.8, 6.7), "BA": (10.3, 10.0),
}
CHANNELS = ["ussd", "mobile", "web", "branch", "agent"]
INDUSTRIES = ["banking", "telecom", "oil_gas", "govt", "education",
              "health", "manufacturing", "retail", "informal"]


def _count_by(txns, attr: str) -> dict[str, int]:
    out: dict[str, int] = {}
    for t in txns:
        v = getattr(t, attr, "")
        if v:
            out[v] = out.get(v, 0) + 1
    return out


def _haversine_km(a: str, b: str) -> float:
    import math
    (la1, lo1), (la2, lo2) = STATE_GEO[a], STATE_GEO[b]
    r, dlat, dlon = 6371.0, math.radians(la2 - la1), math.radians(lo2 - lo1)
    h = math.sin(dlat / 2) ** 2 + math.cos(math.radians(la1)) * math.cos(
        math.radians(la2)) * math.sin(dlon / 2) ** 2
    return 2 * r * math.asin(math.sqrt(h))


@dataclass
class Member:
    member_id: str
    rsa_pin: str
    state: str
    salary_monthly_kobo: int
    employer_id: str
    agent_id: str
    device_id: str
    micro_pension: bool
    age: int


@dataclass
class Txn:
    txn_id: str
    member_id: str
    kind: str          # contribution | withdrawal | transfer | inquiry | beneficiary_change
    amount_kobo: int
    channel: str
    state: str
    day: int           # day index in simulation
    minute_of_day: int
    device_id: str
    is_fraud: int = 0
    archetype: str = ""
    # Ground-truth tag for hard-negative events (e.g. "H2c"); "" for
    # normal traffic and for fraud. Evaluation/metadata only — the
    # feature encoders never read it (asserted by the no-leakage test).
    hn_kind: str = ""


@dataclass
class Generator:
    seed: int = 42
    n_members: int = 2000
    n_months: int = 18
    fraud_rate: float = 0.02
    # Fraction of members that receive HARD-NEGATIVE events: legit
    # behaviour that superficially resembles a fraud archetype (label stays
    # 0 — ground truth). Without these the synthetic classes are trivially
    # separable and validation AUC saturates at 1.0, which hides real model
    # weakness. See _inject_hard_negatives for the patterns.
    hard_negative_rate: float = 1.0
    # Wave 19: per-archetype validation support. Per-archetype recall on
    # the chronological validation window (last `val_window_frac` of days)
    # was previously computed on as few as 2-10 fraud transactions (A1
    # support=2, A5 support=10 in the v2 run) — recall 0.0 vs 1.0 there is
    # statistically meaningless. `min_val_support` targets >= this many
    # fraud transactions per archetype inside the validation window by
    # adding extra fraud VICTIMS whose episodes land in that window
    # (oversampling within the fraud class, biased toward the recent
    # window — a documented distribution shift, recorded in the manifest
    # as val_boost_victims). The bound that is NOT crossed is the
    # transaction-level base rate: the boost budget is derived from
    # `max_fraud_txn_rate` (with a 20% safety margin against the total-txn
    # estimate), so the overall fraud rate stays far below 5%. On small
    # datasets the budget binds first and the support target is
    # best-effort (recorded honestly in the manifest).
    min_val_support: int = 30
    max_fraud_txn_rate: float = 0.05
    val_window_frac: float = 0.8
    rng: random.Random = field(init=False)

    # Conservative expected fraud-txn yield per victim episode, used for
    # support accounting (A2 draws randint(4, 8) at injection time; using
    # the low end overshoots rather than undershoots the target). Wave 20:
    # A1 episodes additionally emit a beneficiary_change precursor ~65% of
    # the time (real yield ~1.65); the accounting stays at the low end and
    # the 50% budget safety margin absorbs the difference.
    EPISODE_YIELD = {"A1": 1, "A2": 4, "A3": 1, "A4": 1, "A5": 2}

    def __post_init__(self):
        self.rng = random.Random(self.seed)
        self.members: list[Member] = []
        self.txns: list[Txn] = []
        self._txn_n = 0
        self._hn_ids: set[str] = set()
        self._boost_victims = 0

    # ---------- population ----------
    def _gen_members(self) -> None:
        r = self.rng
        n_employers = max(10, self.n_members // 25)
        n_agents = max(5, self.n_members // 60)
        weights = [0.22 if s == "LA" else 0.12 if s == "FC" else 0.06 if s == "RI"
                   else 0.02 for s in NG_STATES]
        for i in range(self.n_members):
            micro = r.random() < 0.18
            if micro:
                salary = r.randint(30_000, 120_000) * 100  # kobo
            else:
                salary = int(r.lognormvariate(13.0, 0.55)) * 100
                salary = min(max(salary, 70_000 * 100), 3_000_000 * 100)
            self.members.append(Member(
                member_id=f"mem-{i:06d}", rsa_pin=f"PEN{2_000_000_000 + i}",
                state=r.choices(NG_STATES, weights=weights)[0],
                salary_monthly_kobo=salary,
                employer_id=f"emp-{r.randrange(n_employers):05d}",
                agent_id=f"agt-{r.randrange(n_agents):04d}",
                # legit members have their own device; fraud rings share
                device_id=f"dev-m{i:07d}",
                micro_pension=micro, age=r.randint(22, 59)))

    def _next_txn_id(self) -> str:
        self._txn_n += 1
        return f"txn-{self._txn_n:08d}"

    # ---------- normal behaviour ----------
    def _normal_flow(self, dormant_after: dict[str, int] | None = None,
                     hn_windows: dict[str, tuple[int, int]] | None = None,
                     a1_cadence: set[str] | None = None) -> None:
        r = self.rng
        dormant_after = dormant_after or {}
        hn_windows = hn_windows or {}
        a1_cadence = a1_cadence or set()
        for m in self.members:
            stop = dormant_after.get(m.member_id)
            window = hn_windows.get(m.member_id)
            last_day = -10_000
            for month in range(self.n_months):
                if m.micro_pension and r.random() < 0.45:
                    continue  # irregular micro contributions
                if m.member_id in a1_cadence:
                    # Wave 20: A1 victims show an irregular pre-dormancy
                    # remittance cadence (missed months, drifting pay
                    # days) — distinct from the near-monthly payroll
                    # rhythm of H2c retirees. Irregularity is partial
                    # (~35% skipped, wider jitter), not a clean signal.
                    if r.random() < 0.35:
                        continue  # skipped remittance
                    pay_day = month * 30 + r.randint(1, 24)
                else:
                    pay_day = month * 30 + r.randint(1, 7)
                if stop is not None and pay_day >= stop:
                    continue  # member has gone dormant (A1 precursor)
                if window is not None and window[0] <= pay_day < window[1]:
                    continue  # temporary contribution gap (H2 hard negative)
                amt = m.salary_monthly_kobo * (8 + 10) // 100 if not m.micro_pension \
                    else r.randint(2_000, 30_000) * 100
                self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                     "contribution", amt,
                                     r.choice(["web", "mobile", "branch"]),
                                     m.state, pay_day, r.randint(480, 1020),
                                     m.device_id))
                last_day = pay_day
                # device churn: ~2%/month a member replaces their phone and
                # keeps transacting from the new handset (novel device is
                # NOT inherently suspicious — fraud rings share devices,
                # individuals replace them).
                if r.random() < 0.04:
                    m.device_id = f"{m.device_id}-r{month}"
                # occasional withdrawals (retirees / 25% mortgage equity)
                if r.random() < 0.06:
                    wamt = int(m.salary_monthly_kobo * r.uniform(0.5, 6.0))
                    self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                         "withdrawal", wamt,
                                         r.choice(["branch", "web", "ussd",
                                                   "mobile"]),
                                         m.state, pay_day + r.randint(3, 25),
                                         r.randint(540, 960), m.device_id))
                if r.random() < 0.10:
                    self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                         "inquiry", 0, r.choice(CHANNELS),
                                         m.state, pay_day + r.randint(0, 28),
                                         r.randint(0, 1439), m.device_id))
            m_age_days = last_day  # stored for dormancy calc
            m.__dict__["_last_day"] = m_age_days

    # ---------- fraud archetypes ----------
    def _assign_fraud(self) -> tuple[list[tuple], dict[str, int], set[str]]:
        """Pick victims + archetypes + fraud day up-front so the normal flow
        can stop contributions for A1 (dormant-then-large) victims first
        and give them an irregular pre-dormancy cadence (Wave 20)."""
        r = self.rng
        n_fraud = int(self.n_members * self.fraud_rate)
        victims = r.sample(self.members, n_fraud)
        archetypes = ["A1", "A2", "A3", "A4", "A5"]
        assigns, dormant_after, a1_cadence = [], {}, set()
        for vi, m in enumerate(victims):
            kind = r.choice(archetypes)
            day = r.randint(self.n_months * 30 // 2, self.n_months * 30 - 2)
            if kind == "A1":
                stop = max(0, day - r.randint(90, 220))
                dormant_after[m.member_id] = stop
                a1_cadence.add(m.member_id)
            assigns.append((vi, m, kind, day))
        self._boost_val_support(assigns, dormant_after, archetypes,
                                a1_cadence)
        return assigns, dormant_after, a1_cadence

    def _boost_val_support(self, assigns: list[tuple],
                           dormant_after: dict[str, int],
                           archetypes: list[str],
                           a1_cadence: set[str]) -> None:
        """Top up per-archetype support in the chronological validation
        window (last `val_window_frac` of days) with extra victims whose
        fraud episodes land in that window. The number of extra victims is
        capped so the estimated transaction-level fraud rate stays under
        `max_fraud_txn_rate` (with margin) — archetypes are oversampled
        WITHIN the fraud class, never by inflating fraud past the bound."""
        r = self.rng
        # The validation cut train.py applies is int(max_day * frac) over
        # REALISED transaction days, and the normal flow jitters up to
        # (n_months-1)*30 + 7 (pay-day) + 28 (inquiry) = n_months*30 + 5.
        # Target the worst-case window edge so every boosted episode lands
        # inside the realised validation window regardless of jitter.
        worst_max_day = self.n_months * 30 + 5
        cut = int(worst_max_day * self.val_window_frac)
        last_day = self.n_months * 30 - 2
        if last_day < cut or self.min_val_support <= 0:
            return
        support = {a: 0 for a in archetypes}
        for _, _, kind, day in assigns:
            if day >= cut and kind in support:
                support[kind] += self.EPISODE_YIELD[kind]
        # Budget in victims: estimated total txns (normal flow ~1.06 per
        # member-month plus ~2.6 hard-negative events per member) times
        # the rate cap, with a 50% safety margin — the estimate runs high
        # on small datasets (dormancy/H2 gaps cut the normal flow), and
        # the documented bound (base rate <= 5%) takes precedence over
        # the support target.
        est_total = self.n_members * self.n_months * 1.06 \
            + self.n_members * 2.6
        est_existing = sum(self.EPISODE_YIELD[k] for _, _, k, _ in assigns)
        budget_txns = est_total * self.max_fraud_txn_rate * 0.5
        remaining_victims = int(max(0.0, budget_txns - est_existing)
                                / sum(self.EPISODE_YIELD.values())
                                * len(self.EPISODE_YIELD))
        victim_ids = {m.member_id for _, m, _, _ in assigns}
        pool = [m for m in self.members if m.member_id not in victim_ids]
        r.shuffle(pool)
        boost = 0
        for arch in archetypes:
            while (support.get(arch, 0) < self.min_val_support
                   and pool and boost < remaining_victims):
                m = pool.pop()
                day = r.randint(cut, last_day)
                if arch == "A1":
                    stop = max(0, day - r.randint(90, 220))
                    dormant_after[m.member_id] = stop
                    a1_cadence.add(m.member_id)
                assigns.append((len(assigns), m, arch, day))
                support[arch] += self.EPISODE_YIELD[arch]
                boost += 1
        self._boost_victims = boost

    def _inject_fraud(self, assigns: list[tuple]) -> None:
        r = self.rng
        for vi, m, kind, day in assigns:
            # fraud rings reuse devices across victims (bust-out / ATO rings)
            ring_dev = f"dev-ring-{vi // 3:04d}"
            if kind == "A1":  # dormant-then-large
                big = int(m.salary_monthly_kobo * r.uniform(3.5, 9))
                # 30% of A1 fraud runs on the victim's own (or a previously
                # seen) device — phishing/SIM-swap is not the only path —
                # so "own device" is not a free pass for the model.
                dev = ring_dev if r.random() < 0.6 else m.device_id
                # Wave 20: the strike usually flips to a channel the
                # member never used for remittances (ussd; web in ~25% —
                # web IS in most members' contribution history, keeping
                # channel overlap with H2c honest).
                chan = "ussd" if r.random() < 0.75 else "web"
                # Wave 20: ~65% of A1 episodes are preceded (1-25 days)
                # by a beneficiary/nominee change on the strike device —
                # the takeover precursor. It is part of the fraud
                # episode, so it carries is_fraud=1 / archetype A1
                # (same convention as A5's precursor). H2c retirees get
                # a rarer, more distant legit change (see _inject_hard_
                # negatives) so the signal separates but overlaps.
                if r.random() < 0.65:
                    bc_day = max(0, day - r.randint(1, 25))
                    self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                         "beneficiary_change", 0, "web",
                                         m.state, bc_day, r.randint(0, 1439),
                                         dev, 1, "A1"))
                self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                     "withdrawal", big, chan,
                                     m.state, day, r.randint(0, 1439),
                                     dev, 1, "A1"))
            elif kind == "A2":  # velocity spike
                # Wave 21 realism: real velocity fraud is channel/IP
                # hopping — the ring drives the burst across channels
                # (app session, USSD fallback, web) and cycles handsets
                # (SIM-swap / ring devices), with jittered spacing and
                # varying small amounts. The pre-Wave-21 generator
                # hammered one fixed channel ("mobile") from the
                # victim's own device at a fixed 0.3x salary — a
                # generator-given surface the model overfit, which is
                # why the throttle mutation evaded it (see
                # docs/ML-A2-A4-EVASION.md).
                base_min = r.randint(0, 1400)
                burst_devs = [m.device_id] + \
                    [f"{ring_dev}-a2{k}"
                     for k in range(r.randint(1, 2))]
                for k in range(r.randint(4, 8)):
                    chan = r.choices(["mobile", "web", "ussd"],
                                     weights=[0.55, 0.25, 0.20])[0]
                    self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                         r.choice(["withdrawal", "transfer"]),
                                         int(m.salary_monthly_kobo
                                             * r.uniform(0.15, 0.45)),
                                         chan, m.state, day,
                                         min(base_min + k * r.randint(1, 15),
                                             1439),
                                         r.choice(burst_devs), 1, "A2"))
            elif kind == "A3":  # geo-jump
                far_opts = [s for s in NG_STATES
                            if _haversine_km(m.state, s) > 700]
                far = r.choice(far_opts) if far_opts else max(
                    NG_STATES, key=lambda s: _haversine_km(m.state, s))
                # Wave 21 realism: the jump is not a clockwork 45-minute
                # mobile-only hop on the victim's daily driver — the gap
                # varies (20-120 min), the withdrawal channel varies,
                # and ~25% ride a fresh ring device (SIM-swap path).
                inq_min = r.randint(420, 1290)
                dev = m.device_id if r.random() < 0.75 else ring_dev
                chan = "mobile" if r.random() < 0.7 else "web"
                self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                     "inquiry", 0, "mobile", m.state, day,
                                     inq_min, m.device_id, 0))
                self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                     "withdrawal",
                                     int(m.salary_monthly_kobo
                                         * r.uniform(1.2, 2.0)),
                                     chan, far, day,
                                     min(inq_min + r.randint(20, 120),
                                         1439), dev, 1, "A3"))
            elif kind == "A4":  # agent bust-out: agent's device across many RSAs
                # Wave 21 realism: the drain is not a clockwork 10:00
                # "agent"-channel withdrawal of exactly 2x salary —
                # agents cash out through the day, amounts vary, and
                # ~30% route via web/ussd on the agent's own handset
                # (assisted withdrawal), so the agent CHANNEL alone is
                # not the whole footprint (the shared agent DEVICE is).
                chan = "agent" if r.random() < 0.7 \
                    else r.choice(["web", "ussd"])
                self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                     "withdrawal",
                                     int(m.salary_monthly_kobo
                                         * r.uniform(1.5, 4.0)),
                                     chan, m.state, day,
                                     r.randint(480, 1200),
                                     f"dev-agent-{m.agent_id}", 1, "A4"))
            else:  # A5 account takeover
                dev = ring_dev if r.random() < 0.6 else m.device_id
                self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                     "beneficiary_change", 0, "web",
                                     m.state, day, 200, dev, 1, "A5"))
                self.txns.append(Txn(self._next_txn_id(), m.member_id,
                                     "withdrawal",
                                     int(m.salary_monthly_kobo * 3.0), "web",
                                     m.state, day, 260, dev, 1, "A5"))

    # ---------- hard negatives (legit, fraud-looking) ----------
    def _assign_hard_negatives(self, fraud_victims: set[str]
                               ) -> tuple[list[tuple], dict[str, tuple[int, int]]]:
        """Pick non-victim members for hard-negative events. H2 patterns
        need a temporary contribution gap, returned as `hn_windows` so the
        normal flow can honour it."""
        r = self.rng
        pool = [m for m in self.members if m.member_id not in fraud_victims]
        n_hn = min(len(pool), int(self.n_members * self.hard_negative_rate))
        chosen = r.sample(pool, n_hn)
        # H2c/H6/H9 are deep-overlap variants: on every per-transaction
        # feature they are indistinguishable from A1/A5 — only the graph
        # context (device not part of a fraud ring) separates them. They
        # are what keeps validation AUC honest.
        kinds = ["H1", "H2a", "H2b", "H2c", "H3", "H4", "H5",
                 "H6", "H7", "H8", "H9", "H2c", "H6",
                 "H2c", "H6", "H9", "H2c", "H6"]
        assigns, windows = [], {}
        for i, m in enumerate(chosen):
            kind = kinds[i % len(kinds)]
            day = r.randint(self.n_months * 30 // 4,
                            self.n_months * 30 - 2)
            if kind in ("H2a", "H2b", "H2c") or (
                    kind == "H6" and r.random() < 0.6):
                gap = r.randint(90, 220)
                start = max(0, day - gap)
                windows[m.member_id] = (start, day)
            assigns.append((i, m, kind, day))
        return assigns, windows

    def _inject_hard_negatives(self, assigns: list[tuple]) -> None:
        """Legit events (is_fraud=0, no archetype) that resemble fraud:

          H1 salary-day bulk spike: one employer remits a catch-up batch —
             several RSAs of the same employer receive 2-3 months of
             contributions in a single branch-desk posting on one day.
             Looks like an amount spike / coordinated burst.
          H2a dormant-then-small reactivation: after a 3-7 month gap the
             member resumes with a SMALL voluntary contribution over ussd
             (A1's channel) — dormancy without the large drain.
          H2b dormant-then-modest-withdrawal: retiree takes a legitimate
             partial (25%-equity-style) withdrawal after a contribution
             gap — A1-shaped but on the member's own device.
          H3 family device sharing (rare): two related members share one
             handset for a few inquiries/contributions — device is novel
             to each account yet perfectly legitimate.
          H4 agent farming legit enrolments: a field agent's device touches
             many RSAs for enrolment inquiries and first small
             contributions — A4's footprint without the drain.
          H5 near-threshold top-ups: voluntary contributions of 1.5-3.5x
             monthly salary — large-but-legit amounts near the fraud
             magnitude range.
          H2c dormant-then-large-LEGIT: a retiree/inheritor empties part of
             an RSA (3-6x salary) after a long gap — the exact A1 shape,
             but on the member's own device via branch/ussd.
          H6 new-device withdrawal: member replaced a lost phone and makes
             a legitimate withdrawal on the NEW device — novel device +
             withdrawal, the A1/A5 surface, with clean ownership.
          H7 travel: member legitimately transacts (inquiry + withdrawal)
             from a far state while travelling on their own device —
             A3's geo-jump shape without the takeover.
          H8 payday burst: 3-6 small legit transactions (balance checks,
             airtime transfers, contribution) inside an hour on payday —
             throttled A2 velocity shape.
        """
        r = self.rng
        family_dev: dict[str, str] = {}

        def add(hn_kind: str = "", **kw) -> None:
            t = Txn(self._next_txn_id(), hn_kind=hn_kind, **kw)
            self._hn_ids.add(t.txn_id)
            self.txns.append(t)

        for i, m, kind, day in assigns:
            if kind == "H1":
                # bulk catch-up remittance: 2-3 months in one posting
                months_caught = r.randint(2, 3)
                amt = (m.salary_monthly_kobo * (8 + 10) // 100) * months_caught \
                    if not m.micro_pension else r.randint(60_000, 200_000) * 100
                add(hn_kind=kind, member_id=m.member_id, kind="contribution",
                    amount_kobo=amt, channel="branch", state=m.state,
                    day=day, minute_of_day=r.randint(480, 1020),
                    device_id=m.device_id)
            elif kind == "H2a":
                amt = int(m.salary_monthly_kobo * r.uniform(0.10, 0.40))
                add(hn_kind=kind, member_id=m.member_id, kind="contribution",
                    amount_kobo=max(amt, 100), channel="ussd", state=m.state,
                    day=day, minute_of_day=r.randint(0, 1439),
                    device_id=m.device_id)
            elif kind == "H2b":
                amt = int(m.salary_monthly_kobo * r.uniform(0.8, 2.2))
                add(hn_kind=kind, member_id=m.member_id, kind="withdrawal",
                    amount_kobo=amt, channel="ussd", state=m.state,
                    day=day, minute_of_day=r.randint(0, 1439),
                    device_id=m.device_id)
            elif kind == "H2c":
                # Big legit withdrawal after a gap (retiree 25% lump sum)
                # — the exact A1 silhouette on pre-Wave-20 features.
                # Wave 20 sharpens the distinction without making it
                # trivial:
                #  * STAGED drains, not one event: a first draw of 3-7x
                #    salary, then a SMALLER second draw (25-60% of the
                #    first) 5-20 days later — so the second draw carries
                #    a near-1 prior-max/current ratio, unlike A1's
                #    single maximal strike.
                #  * CHANNEL CONSISTENT with the member's own history
                #    (branch/web/mobile — channels payroll remittances
                #    use — 85% of the time; ussd otherwise, overlapping
                #    A1's usual flip).
                #  * ~15% of episodes include a legit beneficiary/nominee
                #    update 15-80 days BEFORE the first draw (retirees
                #    tidy their records around retirement) — distant
                #    enough to differ from A1's 1-25 day precursor but
                #    overlapping at the edges.
                #  * Half the time the phone was also replaced during the
                #    gap (device novelty stays a shared surface).
                if r.random() < 0.15:
                    add(hn_kind=kind, member_id=m.member_id,
                        kind="beneficiary_change", amount_kobo=0,
                        channel=r.choice(["web", "branch"]), state=m.state,
                        day=max(0, day - r.randint(15, 80)),
                        minute_of_day=r.randint(480, 1020),
                        device_id=m.device_id)
                first = int(m.salary_monthly_kobo * r.uniform(3.0, 7.0))
                chan = (r.choice(["branch", "web", "mobile"])
                        if r.random() < 0.85 else "ussd")
                dev = (f"dev-m{m.member_id[4:]}-new"
                       if r.random() < 0.5 else m.device_id)
                add(hn_kind=kind, member_id=m.member_id, kind="withdrawal",
                    amount_kobo=first, channel=chan, state=m.state,
                    day=day, minute_of_day=r.randint(0, 1439), device_id=dev)
                add(hn_kind=kind, member_id=m.member_id, kind="withdrawal",
                    amount_kobo=max(int(first * r.uniform(0.25, 0.6)), 100),
                    channel=chan, state=m.state,
                    day=min(day + r.randint(5, 20), self.n_months * 30 - 1),
                    minute_of_day=r.randint(0, 1439), device_id=dev)
            elif kind == "H6":
                # phone replaced (often during a dormant gap): legit
                # withdrawal on a brand-new device — A1's exact shape
                for rep in range(2):
                    new_dev = f"dev-m{m.member_id[4:]}-new{rep or ''}"
                    amt = int(m.salary_monthly_kobo * r.uniform(0.5, 6.0))
                    add(hn_kind=kind, member_id=m.member_id, kind="withdrawal",
                        amount_kobo=amt,
                        channel=r.choice(["mobile", "ussd"]), state=m.state,
                        day=min(day + rep * r.randint(1, 10),
                                self.n_months * 30 - 1),
                        minute_of_day=r.randint(0, 1439), device_id=new_dev)
            elif kind == "H9":
                # legit beneficiary update after moving banks, then a
                # withdrawal — A5's sequence without the takeover
                new_dev = f"dev-m{m.member_id[4:]}-new"
                add(hn_kind=kind, member_id=m.member_id, kind="beneficiary_change",
                    amount_kobo=0, channel="web", state=m.state, day=day,
                    minute_of_day=200, device_id=new_dev)
                amt = int(m.salary_monthly_kobo * r.uniform(1.0, 4.0))
                add(hn_kind=kind, member_id=m.member_id, kind="withdrawal",
                    amount_kobo=amt, channel="web", state=m.state, day=day,
                    minute_of_day=260, device_id=new_dev)
            elif kind == "H7":
                # travel: legit activity from a far state, own device
                far_opts = [s for s in NG_STATES
                            if _haversine_km(m.state, s) > 700]
                far = r.choice(far_opts) if far_opts else max(
                    NG_STATES, key=lambda s: _haversine_km(m.state, s))
                add(hn_kind=kind, member_id=m.member_id, kind="inquiry", amount_kobo=0,
                    channel="mobile", state=m.state, day=day,
                    minute_of_day=700, device_id=m.device_id)
                amt = int(m.salary_monthly_kobo * r.uniform(0.5, 2.0))
                add(hn_kind=kind, member_id=m.member_id, kind="withdrawal",
                    amount_kobo=amt, channel="mobile", state=far, day=day,
                    minute_of_day=745, device_id=m.device_id)
            elif kind == "H8":
                # payday burst: several small txns inside ~an hour on
                # payday. Wave 21: ~40% of bursts legitimately span
                # channels (balance check on ussd, transfer on mobile,
                # top-up on web) so burst channel diversity stays an
                # honest OVERLAP with the new channel-hopping A2, not a
                # free separator.
                base_min = r.randint(0, 1400)
                mixed = r.random() < 0.4
                for k in range(r.randint(3, 6)):
                    add(hn_kind=kind, member_id=m.member_id,
                        kind=r.choice(["inquiry", "transfer", "contribution"]),
                        amount_kobo=int(m.salary_monthly_kobo * 0.3)
                        if k % 3 else 0,
                        channel=(r.choice(["mobile", "ussd", "web"])
                                 if mixed and k else "mobile"),
                        state=m.state, day=day,
                        minute_of_day=min(base_min + k * r.randint(3, 15),
                                          1439),
                        device_id=m.device_id)
            elif kind == "H3":
                dev = family_dev.setdefault(
                    m.member_id, f"dev-family-{i // 2:05d}")
                for k in range(r.randint(1, 3)):
                    add(hn_kind=kind, member_id=m.member_id,
                        kind=r.choice(["inquiry", "contribution"]),
                        amount_kobo=r.randint(5_000, 80_000) * 100 if k else 0,
                        channel=r.choice(["mobile", "ussd"]), state=m.state,
                        day=day + k * r.randint(0, 3),
                        minute_of_day=r.randint(0, 1439), device_id=dev)
            elif kind == "H4":
                dev = f"dev-agent-{m.agent_id}"
                add(hn_kind=kind, member_id=m.member_id, kind="inquiry", amount_kobo=0,
                    channel="agent", state=m.state, day=day,
                    minute_of_day=r.randint(480, 1020), device_id=dev)
                add(hn_kind=kind, member_id=m.member_id, kind="contribution",
                    amount_kobo=r.randint(2_000, 50_000) * 100,
                    channel="agent", state=m.state, day=day,
                    minute_of_day=r.randint(480, 1020), device_id=dev)
            else:  # H5 near-threshold voluntary top-up
                amt = int(m.salary_monthly_kobo * r.uniform(1.5, 3.5))
                add(hn_kind=kind, member_id=m.member_id, kind="contribution",
                    amount_kobo=amt, channel=r.choice(["mobile", "web"]),
                    state=m.state, day=day, minute_of_day=r.randint(0, 1439),
                    device_id=m.device_id)

    # ---------- run ----------
    def run(self, out: Path) -> dict:
        out.mkdir(parents=True, exist_ok=True)
        self._gen_members()
        assigns, dormant_after, a1_cadence = self._assign_fraud()
        fraud_victims = {m.member_id for _, m, _, _ in assigns}
        hn_assigns, hn_windows = self._assign_hard_negatives(fraud_victims)
        self._normal_flow(dormant_after, hn_windows, a1_cadence)
        self._inject_fraud(assigns)
        self._inject_hard_negatives(hn_assigns)
        self.txns.sort(key=lambda t: (t.day, t.minute_of_day))
        members_p = out / "members.jsonl"
        txns_p = out / "transactions.jsonl"
        with open(members_p, "w") as f:
            for m in self.members:
                d = asdict(m); d.pop("_last_day", None)
                f.write(json.dumps(d) + "\n")
        with open(txns_p, "w") as f:
            for t in self.txns:
                f.write(json.dumps(asdict(t)) + "\n")
        h = hashlib.sha256()
        for p in (members_p, txns_p):
            h.update(p.read_bytes())
        fraud_txns = sum(t.is_fraud for t in self.txns)
        # Exact per-archetype support in the chronological validation
        # window — the same cut train.py applies (last 20% of days).
        max_day = max(t.day for t in self.txns)
        val_cut = int(max_day * self.val_window_frac)
        val_support: dict[str, int] = {}
        for t in self.txns:
            if t.is_fraud and t.day >= val_cut and t.archetype:
                val_support[t.archetype] = val_support.get(t.archetype, 0) + 1
        manifest = {"seed": self.seed, "members": len(self.members),
                    "transactions": len(self.txns),
                    "fraud_txns": fraud_txns,
                    "fraud_txn_rate": round(fraud_txns / len(self.txns), 6),
                    "fraud_victims": len({t.member_id for t in self.txns
                                          if t.is_fraud}),
                    "val_boost_victims": self._boost_victims,
                    "val_support_per_archetype": dict(sorted(
                        val_support.items())),
                    "hard_negative_txns": sum(
                        1 for t in self.txns
                        if not t.is_fraud and t.txn_id in self._hn_ids),
                    "hard_negative_by_kind": dict(sorted(
                        _count_by(self.txns, "hn_kind").items())),
                    "dataset_sha256": h.hexdigest()}
        (out / "manifest.json").write_text(json.dumps(manifest, indent=2))
        return manifest


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default="/tmp/pfa-data")
    ap.add_argument("--members", type=int, default=2000)
    ap.add_argument("--months", type=int, default=18)
    ap.add_argument("--seed", type=int, default=42)
    args = ap.parse_args()
    g = Generator(seed=args.seed, n_members=args.members, n_months=args.months)
    print(json.dumps(g.run(Path(args.out)), indent=2))


if __name__ == "__main__":
    main()
