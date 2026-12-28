"""Deterministic rule/keyword-driven NLU for the voice-first pension advisor.

HEURISTIC v1 — documented honestly: language detection and intent
classification are keyword/character heuristic scorers, NOT a trained
model. They are deterministic (same input -> same output), unit-tested,
and good enough for short pension-domain utterances. Ambiguous or empty
input resolves to the ``general_info`` intent and ``en`` language.

Languages: en (English), pcm (Nigerian Pidgin), yo (Yoruba),
ha (Hausa), ig (Igbo).
"""

from __future__ import annotations

import re

LANGS = ("en", "pcm", "yo", "ha", "ig")

INTENTS = (
    "balance_inquiry",
    "contribution_history",
    "retirement_projection",
    "next_contribution_due",
    "verify_receipt_explain",
    "complaint_escalation",
    "general_info",
)

# ---------------------------------------------------------------------------
# Language detection
# ---------------------------------------------------------------------------

# Diacritic/extended characters that strongly identify a language.
# (Single characters only — a digraph like "gb" must never be matched as
# its ASCII letters, or English words like "balance" false-positive.)
_YO_CHARS = "ẹẹ́ọọ́ṣṣ́ṢẸỌńǹ"
_HA_CHARS = "ɓɗƙƴƁƊƘƳ"
_IG_CHARS = "ịị́ọụṅỊỌỤṄ"

# Keyword scores per language. Multi-word phrases are matched as substrings
# of the lowercased text; single words on word boundaries. Scores are the
# number of distinct hits.
_LANG_KEYWORDS = {
    "pcm": [
        "wetin", "dey", "na ", " i don", "no be", "wahala", "palava",
        "abeg", "sha", "una", "sabi", "wan ", "chop", "kudi", "how much i get",
        "my money", "i no", "una people", "pesin", "make i", "wey",
    ],
    "yo": [
        "báwo", "jẹ́", "rẹ", "owó", "ìsanwó", "ìsimi", "ọdún", "kí ni",
        "mo fẹ́", "bálàńsì", "ọ̀pọ̀", "ìbéèrè", "èmi", "ninu", "owo mi",
        "elo ni", "sanwo", "pensiooni", "retire",
    ],
    "ha": [
        "nawa", "kudin", "kudi", "za ni", "zan ", "ina", "shine", "gudummawa",
        "ritaya", "albashi", "wata", "shekaru", "yaya", "me kake", "na biya",
        "rasit", "koka", "balans", "asusun", "fanke", "fansho",
    ],
    "ig": [
        "ego m", "ego", "kedu", "ole", "bụ", "ụtụ", "ezumike", "ọrụ",
        "ọnwa", "afọ", "nnata", "kwụrụ", "chọrọ", "nye m", "akaụntụ",
        "mkpesa", "gị", "m nwere", "penison",
    ],
    "en": [
        "balance", "how much", "my pension", "contribution", "retire",
        "receipt", "verify", "complaint", "statement", "account", "what is",
        "when is", "next", "history", "projection", "due", "pension",
    ],
}


def _word_hit(text: str, kw: str) -> bool:
    kw = kw.strip()
    if " " in kw:
        return kw in text
    return re.search(r"(?<![a-zà-ȳɓ-ỹ])" + re.escape(kw) + r"(?![a-zà-ȳɓ-ỹ])", text) is not None


def detect_language(text: str) -> tuple[str, float]:
    """Detect the language of *text* among en/pcm/yo/ha/ig.

    Returns (lang, confidence). confidence is a heuristic score in [0,1]:
    0.0 when there is no signal (defaults to en), up to 0.95 for strong
    diacritic + keyword agreement. Heuristic v1 — see module docstring.
    """
    t = (text or "").lower()
    if not t.strip():
        return "en", 0.0

    scores = {lang: 0 for lang in LANGS}

    # Diacritic evidence is strong: weight it 3x a keyword hit.
    for ch in _YO_CHARS:
        if ch in t:
            scores["yo"] += 3
            break
    for ch in _HA_CHARS:
        if ch in t:
            scores["ha"] += 3
            break
    for ch in _IG_CHARS:
        if ch in t:
            scores["ig"] += 3
            break

    for lang, kws in _LANG_KEYWORDS.items():
        for kw in kws:
            if _word_hit(t, kw):
                scores[lang] += 1

    # Tie-break prefers a non-English hit: English pension vocabulary
    # (balance, account, statement...) is loaned into pcm/yo/ha/ig daily,
    # while a pcm/yo/ha/ig keyword in an English utterance is rare.
    order = ("pcm", "yo", "ha", "ig", "en")
    best = max(order, key=lambda l: scores[l])
    if scores[best] == 0:
        return "en", 0.0
    total = sum(scores.values())
    confidence = min(0.95, 0.5 + 0.45 * (scores[best] / max(total, 1)))
    return best, round(confidence, 2)


# ---------------------------------------------------------------------------
# Intent classification
# ---------------------------------------------------------------------------

# Ordered keyword lists per intent, per language. First intent with the
# highest distinct-hit score wins; ties break in INTENTS order.
_INTENT_KEYWORDS = {
    "balance_inquiry": {
        "en": ["balance", "how much", "how much do i have", "my savings", "my money", "what is in my account"],
        "pcm": ["balance", "how much i get", "wetin dey my account", "how much dey", "my money"],
        "yo": ["bálàńsì", "elo ni mo ni", "owo mi", "owo to ku", "iye owo", "balance"],
        "ha": ["balans", "nawa ne", "kudina", "kudin da nake da shi", "yawan kudin", "balance"],
        "ig": ["ego m", "ole ego", "ego m nwere", "ego di na akauntu m", "balance"],
    },
    "contribution_history": {
        "en": ["contribution history", "my contributions", "payment history", "statement", "what have i paid", "contributions"],
        "pcm": ["wetin i don pay", "my contributions", "payment history", "statement", "contributions wey i don pay"],
        "yo": ["awon owo ti mo san", "isanwo mi", "ìtàn ìsanwó", "statement", "owo ti mo ti sanwo"],
        "ha": ["abin da na biya", "gudummawar da na biya", "tarihin biya", "bayanin biya", "gudummawa"],
        "ig": ["ihe m kwuru", "utu m kwuru", "akuko utu m", "utu m", "ihe m kwụrụ"],
    },
    "retirement_projection": {
        "en": ["retirement", "retire", "projection", "pension when i retire", "what will i get", "when i retire"],
        "pcm": ["retire", "pension", "wetin i go chop", "wetin i go collect", "when i retire"],
        "yo": ["ìsimi", "owo isimi", "retire", "ti mo ba retire", "pensiooni"],
        "ha": ["ritaya", "zan yi ritaya", "fansho", "idan na yi ritaya", "albashin ritaya"],
        "ig": ["ezumike", "ọrụ ezumike", "mgbe m gachara ọrụ", "retire", "penison"],
    },
    "next_contribution_due": {
        "en": ["next contribution", "when is my next", "when do i pay next", "contribution due", "due date"],
        "pcm": ["next contribution", "when i go pay next", "which month i go pay", "contribution due"],
        "yo": ["owo mi to tele", "isanwo to nbo", "omo osu wo ni mo ma san", "next contribution"],
        "ha": ["gudummawa ta gaba", "lokacin biya na gaba", "yaushe zan biya", "next contribution"],
        "ig": ["utu m na-esote", "utu ozo", "onwa ozo", "next contribution"],
    },
    "verify_receipt_explain": {
        "en": ["receipt", "verify", "verification code", "confirm payment", "proof of payment"],
        "pcm": ["receipt", "verify", "confirm my payment", "proof"],
        "yo": ["eri isanwo", "receipt", "verify", "ijerisi"],
        "ha": ["rasit", "receipt", "tabbatar da biya", "verify"],
        "ig": ["akwụkwọ nnata", "nnata", "receipt", "kwenye", "verify"],
    },
    "complaint_escalation": {
        "en": ["complaint", "complain", "problem", "issue", "not happy", "speak to someone", "human", "agent"],
        "pcm": ["complain", "wahala", "palava", "i no happy", "i wan see person", "problem"],
        "yo": ["ìṣòro", "mo ni isoro", "ibanuje", "complain", "wahala"],
        "ha": ["koka", "complain", "matsala", "ba na farin ciki", "maganin"],
        "ig": ["mkpesa", "complain", "nsogbu", "achọghị m", "nsogbu m"],
    },
}

# ---------------------------------------------------------------------------
# Slot extraction (deterministic, regex-based)
# ---------------------------------------------------------------------------

_YEARS_RE = re.compile(r"\b(?:in|for|fun|har|ruo)\s+(\d{1,2})\s*(?:years|year|yrs|odun|ọdún|shekaru|afọ)\b", re.I)
_YEARS_RE2 = re.compile(r"\b(\d{1,2})\s*(?:years|year|yrs|odun|ọdún|shekaru|afọ)\b", re.I)
_AMOUNT_RE = re.compile(r"(?:₦|n)?\s*(\d[\d,]*(?:\.\d{1,2})?)\s*(?:naira|k)?\b", re.I)
_MONTH_RE = re.compile(r"\b(20\d{2})-(0[1-9]|1[0-2])\b")


def extract_slots(text: str) -> dict:
    """Extract simple slots: years (projection horizon) and amount_naira."""
    slots: dict = {}
    m = _YEARS_RE.search(text or "") or _YEARS_RE2.search(text or "")
    if m:
        years = int(m.group(1))
        if 1 <= years <= 45:
            slots["years"] = years
    m = _MONTH_RE.search(text or "")
    if m:
        slots["period"] = f"{m.group(1)}-{m.group(2)}"
    # Amounts: only when an explicit naira marker is present (avoid
    # swallowing years as amounts).
    for m in _AMOUNT_RE.finditer(text or ""):
        has_marker = "naira" in (text or "").lower() or "₦" in (text or "")
        if not has_marker:
            break
        try:
            amount = float(m.group(1).replace(",", ""))
        except ValueError:
            continue
        if amount >= 100:
            slots["amount_naira"] = amount
            break
    return slots


def classify_intent(text: str, lang: str | None = None) -> str:
    """Classify *text* into one of INTENTS. Deterministic: highest
    distinct keyword-hit count wins, ties break in INTENTS order,
    zero hits -> general_info."""
    t = (text or "").lower()
    best_intent, best_score = "general_info", 0
    for intent in INTENTS:
        if intent == "general_info":
            continue
        score = 0
        per_lang = _INTENT_KEYWORDS[intent]
        langs = [lang] if lang in per_lang else list(per_lang)
        # Always include English keywords (code-switching is the norm).
        if "en" not in langs:
            langs.append("en")
        for lg in langs:
            for kw in per_lang.get(lg, []):
                if kw.lower() in t:
                    score += 1
        if score > best_score:
            best_intent, best_score = intent, score
    return best_intent


def advise(text: str, lang: str | None = None) -> dict:
    """Full NLU pass: language detection (unless hinted), intent
    classification, slot extraction. Returns the /advise response body."""
    text = (text or "").strip()
    if lang and lang in LANGS:
        detected, confidence = lang, 1.0
    else:
        detected, confidence = detect_language(text)
    intent = classify_intent(text, detected)
    return {
        "intent": intent,
        "slots": extract_slots(text),
        "lang": detected,
        "lang_confidence": confidence,
        "reply_template_key": f"{intent}.{detected}",
    }
