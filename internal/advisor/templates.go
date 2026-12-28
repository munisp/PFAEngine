package advisor

// templates.go — the advisor's answer templates per intent and language
// (en / pcm / yo / ha / ig). Placeholders are {{snake_case}} tokens
// substituted from real ledger data at render time; unknown tokens are
// left blank rather than leaking a raw placeholder to a member.
//
// Translations are human-written, professional register v1 (reviewed for
// meaning, not yet by a certified translator — see docs/ADVISOR.md
// caveats). English is the canonical wording; other languages mirror it.

import "strings"

// templates[intent][lang] — every intent has all five languages.
var templates = map[string]map[string]string{
	IntentBalanceInquiry: {
		"en":  "Your RSA balance is {{balance}}.",
		"pcm": "Your RSA balance na {{balance}}.",
		"yo":  "Bálàńsì àkáǹtì RSA rẹ ni {{balance}}.",
		"ha":  "Balans ɗin asusunka na RSA shine {{balance}}.",
		"ig":  "Ego dị n'akaụntụ RSA gị bụ {{balance}}.",
	},
	IntentContributionHistory: {
		"en":  "You have made {{count}} contribution(s) totalling {{total}}. Your last contribution was on {{last_date}}.",
		"pcm": "You don make {{count}} contribution(s) wey reach {{total}}. Your last contribution na {{last_date}}.",
		"yo":  "O ti san ìdásílẹ̀ lẹ́ẹ̀ {{count}} sí, tó papọ̀ jẹ́ {{total}}. Ìsanwó ìgbẹ́yìn rẹ wáyé ní ọjọ́ {{last_date}}.",
		"ha":  "Ka biya gudummawa sau {{count}}, dukka sun kai {{total}}. Biyan ka na ƙarshe shi ne a ranar {{last_date}}.",
		"ig":  "Ị kwụla ụtụ ugboro {{count}}, ha jikọrọ ruo {{total}}. Ụtụ ikpeazụ ị kwụrụ bụ na {{last_date}}.",
	},
	IntentRetirementProjection: {
		"en": "If you keep contributing {{monthly}} monthly for {{years}} more year(s), your estimated monthly pension would be about {{pension}}. " +
			"(This is an estimate, not a guarantee — your actual pension depends on investment returns and PenCom rules.)",
		"pcm": "If you dey contribute {{monthly}} every month for {{years}} more year(s), the pension wey you fit dey collect every month go dey around {{pension}}. " +
			"(Na estimate o — no be guarantee; your real pension go depend on investment returns and PenCom rules.)",
		"yo": "Bí o bá máa san {{monthly}} ní oṣù kọ̀ọ̀kan fún àfikún ọdún {{years}}, owó ìsimi tí o lè máa gba ní oṣù kọ̀ọ̀kan lè jẹ́ bíi {{pension}}. " +
			"(Ìṣirò lásán ni èyí — kì í ṣe ìlérí; owó ìsimi rẹ tòótọ́ yóò sinmọ̀ èrè ìdókòwò àti òfin PenCom.)",
		"ha": "Idan ka ci gaba da biyan {{monthly}} kowane wata har shekaru {{years}} masu zuwa, albashin ritayarka a kowane wata zai iya zama kusan {{pension}}. " +
			"(Hasashe ne kawai — ba tabbaci ba ne; hakikanin albashinka zai dogara ne akan ribar zuba jari da dokokin PenCom.)",
		"ig": "Ọ bụrụ na ị na-akwụ {{monthly}} kwa ọnwa ruo afọ {{years}} ọzọ, ego ezumike ị nwere ike inata kwa ọnwa nwere ike ịbụ ihe dị ka {{pension}}. " +
			"(Nsọpụrụ/estimation naanị — ọ bụghị nkwa; ego ezumike gị n'ezie ga-adabere na uru itinye ego na iwu PenCom.)",
	},
	IntentNextContributionDue: {
		"en":  "Your next contribution is due for {{next_due}}.",
		"pcm": "Your next contribution na for {{next_due}}.",
		"yo":  "Ìsanwó rẹ tó tẹ̀le jẹ́ tóṣù {{next_due}}.",
		"ha":  "Biyan gudummawarka na gaba shine na watan {{next_due}}.",
		"ig":  "Ụtụ gị na-esote bụ nke ọnwa {{next_due}}.",
	},
	IntentVerifyReceipt: {
		"en": "To verify a receipt or statement: every statement we issue carries a unique verification code. " +
			"Enter the statement ID and its code on the Verify page, or send them to support — we will confirm whether the document is genuine.",
		"pcm": "To verify receipt or statement: every statement wey we dey issue get im own verification code. " +
			"Enter the statement ID and the code for the Verify page, or send dem to support — we go confirm whether the document na real one.",
		"yo": "Láti jẹ́rìí sí ẹ̀rí ìsanwó tàbí ìwé ìṣirò: gbogbo ìwé ìṣirò tí a ń ṣe ní kóòdù ìjẹ́rìsí tìrẹ̀. " +
			"Tẹ nọ́mbà ìwé ìṣirò àti kóòdù rẹ̀ síbò ojú-ìwé Verify, tàbí kí o fi ránṣẹ́ sí àwọn olùrànlọ́wọ́ — a ó jẹ́rì sí bó ṣe jẹ́ òótọ́.",
		"ha": "Domin tabbatar da rasit ko sanarwar asusu: kowace sanarwa da muke fitarwa tana da nasa lambar tabbatarwa. " +
			"Shigar da lambar sanarwar da lambar tabbatarwar a shafin Verify, ko a aika su ma tawagar tallafi — za mu tabbatar da ko takardar ta na gaskiya ne.",
		"ig": "Iji kwenye akwụkwọ nnata ma ọ bụ akwụkwọ akaụntụ: akwụkwọ akaụntụ ọ bụla anyị na-ebupụta nwere koodu nkwenye pụrụ iche. " +
			"Tinye nọmba akwụkwọ akaụntụ na koodu ya na peeji Verify, ma ọ bụ ziga ha ndị nkwado — anyị ga-akwenye ma akwụkwọ ahụ bụ nke ezi.",
	},
	IntentComplaint: {
		"en": "I am sorry you are having trouble. You can open a formal complaint from the Support page — " +
			"our team will review it and respond within 24 hours. For urgent issues you can also visit any of our branches.",
		"pcm": "Sorry say you dey face wahala. You fit open correct complaint from the Support page — " +
			"our people go look am and answer you within 24 hours. If e urgent, you fit still waka go any of our branches.",
		"yo": "A káàánú pé ìṣòro ń dojukò rẹ. O lè ṣí ẹ̀jọ́ tọ́ pé lọ́nà ọ̀fị́sì láti ojú-ìwé Support — " +
			"àwọn ọmọ ẹgbẹ́ wa ó ṣàyẹ̀wò rẹ̀, wọ́n sì ó dáhùn nínú wákàtì mẹ́rìnlélógún. Bí ó bá jẹ́ pàjàwìrì, o tún lè lọ sí ẹ̀yà ilé-iṣẹ́ wa kankan.",
		"ha": "Mun ji haushin wannan matsala. Kana iya buɗe ƙara a hukumance daga shafin Tallafi — " +
			"ƙungiyarmu za ta duba shi ta kuma amsa maka cikin awanni 24. Idan abu na gaggawa ne, kana iya ziyartar kowace reshen ofishinmu.",
		"ig": "Anyị nwere nwetara maka nsogbu a ị na-eche ihu. Ị nwere ike imeghe mkpesa ọchịchị site na peeji Support — " +
			"ndị otu anyị ga-ele ya anya ma za gị ajụjụ n'ime awa iri abụọ na anọ. Oburuna na ọ bụ ihe mberede, ị nwekwara ike ịga ụlọ ọrụ anyị ọ bụla.",
	},
	IntentGeneralInfo: {
		"en": "I can help with your RSA balance, your contribution history, your next contribution due date, " +
			"a retirement projection, receipt verification, or raising a complaint. What would you like to know?",
		"pcm": "I fit help you with your RSA balance, your contribution history, when your next contribution dey due, " +
			"retirement projection, receipt verification, or to raise complaint. Wetin you wan know?",
		"yo": "Mo lè ràn ọ́ lọ́wọ́ lórí bálàńsì RSA rẹ, ìtàn àwọn ìsanwó rẹ, ọjọ́ ìsanwó tó tẹ̀le, " +
			"ìṣirò owó ìsimi, ìjẹ́rìsí ẹ̀rí ìsanwó, tàbí lílàti ṣí ẹ̀jọ́. Kí ni o fẹ́ mọ̀?",
		"ha": "Zan iya taimaka maka game da balans ɗin RSA ɗinka, tarihin gudummawarka, ranar da biya ta gaba take buɗewa, " +
			"hasashen ritaya, tabbatar da rasit, ko yin ƙara. Me kake son sani?",
		"ig": "Enwere m ike inyere gị aka banyere ego RSA gị, akụkọ ụtụ gị, ụbọchị ụtụ gị na-esote ga-eru, " +
			"atụmatụ ezumike, nkwenye akwụkwọ nnata, ma ọ bụ ime mkpesa. Kedu ihe ị chọrọ ịma?",
	},
}

// render substitutes {{tokens}} in the intent/lang template, falling back
// to English for any intent/lang row that is missing.
func render(intent, lang string, vars map[string]string) string {
	byLang, ok := templates[intent]
	if !ok {
		byLang = templates[IntentGeneralInfo]
	}
	tpl, ok := byLang[lang]
	if !ok {
		tpl = byLang["en"]
	}
	for k, v := range vars {
		tpl = strings.ReplaceAll(tpl, "{{"+k+"}}", v)
	}
	// Never leak an unsubstituted token to a member.
	for {
		i := strings.Index(tpl, "{{")
		if i < 0 {
			break
		}
		j := strings.Index(tpl[i:], "}}")
		if j < 0 {
			break
		}
		tpl = tpl[:i] + tpl[i+j+2:]
	}
	return strings.TrimSpace(tpl)
}
