"""Unit tests for the deterministic NLU (heuristic v1)."""

import unittest

import nlu


class TestLanguageDetection(unittest.TestCase):
    def test_english(self):
        lang, conf = nlu.detect_language("What is my account balance?")
        self.assertEqual(lang, "en")
        self.assertGreater(conf, 0)

    def test_pidgin(self):
        lang, _ = nlu.detect_language("Wetin dey my account, how much I get?")
        self.assertEqual(lang, "pcm")

    def test_pidgin_wahala(self):
        lang, _ = nlu.detect_language("Abeg I get wahala with my payment")
        self.assertEqual(lang, "pcm")

    def test_yoruba_diacritics(self):
        lang, _ = nlu.detect_language("Báwo ni ẹ̀mí ṣe lè rí bálàńsì owó ìsimi mi")
        self.assertEqual(lang, "yo")

    def test_hausa(self):
        lang, _ = nlu.detect_language("Nawa ne balans din kudina na ritaya?")
        self.assertEqual(lang, "ha")

    def test_hausa_diacritics(self):
        lang, _ = nlu.detect_language("Ina son sani game da balans ɗina")
        self.assertEqual(lang, "ha")

    def test_igbo(self):
        lang, _ = nlu.detect_language("Kedu ego m nwere na akaụntụ m?")
        self.assertEqual(lang, "ig")

    def test_empty_defaults_english_zero_confidence(self):
        lang, conf = nlu.detect_language("   ")
        self.assertEqual(lang, "en")
        self.assertEqual(conf, 0.0)

    def test_unknown_defaults_english(self):
        lang, conf = nlu.detect_language("zxqw vbnm")
        self.assertEqual(lang, "en")
        self.assertEqual(conf, 0.0)


class TestIntentClassification(unittest.TestCase):
    def test_balance_each_language(self):
        cases = [
            ("What is my balance?", "en"),
            ("Wetin dey my account balance?", "pcm"),
            ("Elo ni owo mi to ku ninu account?", "yo"),
            ("Nawa ne balans kudina?", "ha"),
            ("Ole ego m nwere?", "ig"),
        ]
        for text, lang in cases:
            with self.subTest(text=text):
                self.assertEqual(nlu.classify_intent(text, lang), "balance_inquiry")

    def test_contribution_history(self):
        self.assertEqual(
            nlu.classify_intent("Show me my contribution history", "en"),
            "contribution_history",
        )
        self.assertEqual(
            nlu.classify_intent("Wetin I don pay so far", "pcm"),
            "contribution_history",
        )
        self.assertEqual(
            nlu.classify_intent("Ka n ihe m kwuru", "ig"),
            "contribution_history",
        )

    def test_retirement_projection(self):
        self.assertEqual(
            nlu.classify_intent("What pension will I get when I retire?", "en"),
            "retirement_projection",
        )
        self.assertEqual(
            nlu.classify_intent("Zan yi ritaya bayan shekaru goma", "ha"),
            "retirement_projection",
        )
        self.assertEqual(
            nlu.classify_intent("Wetin I go collect when I retire?", "pcm"),
            "retirement_projection",
        )

    def test_next_contribution_due(self):
        self.assertEqual(
            nlu.classify_intent("When is my next contribution due?", "en"),
            "next_contribution_due",
        )
        self.assertEqual(
            nlu.classify_intent("When I go pay next contribution?", "pcm"),
            "next_contribution_due",
        )

    def test_verify_receipt(self):
        self.assertEqual(
            nlu.classify_intent("How do I verify my receipt?", "en"),
            "verify_receipt_explain",
        )
        self.assertEqual(
            nlu.classify_intent("Ina son tabbatar da rasit", "ha"),
            "verify_receipt_explain",
        )

    def test_complaint(self):
        self.assertEqual(
            nlu.classify_intent("I want to make a complaint, I am not happy", "en"),
            "complaint_escalation",
        )
        self.assertEqual(
            nlu.classify_intent("Abeg I get wahala, I wan see person", "pcm"),
            "complaint_escalation",
        )
        self.assertEqual(
            nlu.classify_intent("Enwere m nsogbu", "ig"),
            "complaint_escalation",
        )

    def test_general_fallback(self):
        self.assertEqual(nlu.classify_intent("hello there", "en"), "general_info")

    def test_deterministic(self):
        a = nlu.classify_intent("balance and complaint", "en")
        b = nlu.classify_intent("balance and complaint", "en")
        self.assertEqual(a, b)


class TestSlots(unittest.TestCase):
    def test_years(self):
        self.assertEqual(nlu.extract_slots("retire in 12 years")["years"], 12)

    def test_period(self):
        self.assertEqual(nlu.extract_slots("payment for 2025-03")["period"], "2025-03")

    def test_amount_with_naira_marker(self):
        self.assertEqual(nlu.extract_slots("I pay ₦25,000 naira monthly")["amount_naira"], 25000.0)

    def test_no_amount_without_marker(self):
        self.assertNotIn("amount_naira", nlu.extract_slots("retire in 12 years"))


class TestAdvise(unittest.TestCase):
    def test_full_pass(self):
        out = nlu.advise("Wetin dey my account balance?")
        self.assertEqual(out["intent"], "balance_inquiry")
        self.assertEqual(out["lang"], "pcm")
        self.assertEqual(out["reply_template_key"], "balance_inquiry.pcm")
        self.assertIsInstance(out["slots"], dict)

    def test_lang_hint_respected(self):
        out = nlu.advise("balance please", lang="yo")
        self.assertEqual(out["lang"], "yo")
        self.assertEqual(out["lang_confidence"], 1.0)
        self.assertEqual(out["intent"], "balance_inquiry")

    def test_invalid_hint_falls_back_to_detection(self):
        out = nlu.advise("what is my balance", lang="xx")
        self.assertEqual(out["lang"], "en")


if __name__ == "__main__":
    unittest.main()
