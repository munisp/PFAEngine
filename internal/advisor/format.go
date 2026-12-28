package advisor

// format.go — naira presentation + privacy redaction for the advisor.

import (
	"fmt"
	"strings"

	"github.com/munisp/pfaengine/internal/money"
)

// FormatNaira renders kobo as "₦1,234,567.89" (thousands separators,
// 2dp). All member-facing amounts in advisor replies use this.
func FormatNaira(k money.Kobo) string {
	neg := k < 0
	v := int64(k)
	if neg {
		v = -v
	}
	whole := v / 100
	frac := v % 100
	digits := fmt.Sprintf("%d", whole)
	// Insert thousands separators.
	var b strings.Builder
	n := len(digits)
	for i, c := range digits {
		if i > 0 && (n-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	sign := ""
	if neg {
		sign = "-"
	}
	return fmt.Sprintf("%s₦%s.%02d", sign, b.String(), frac)
}

// Redact masks long digit runs (RSA PINs, account numbers, NINs) in text
// before it could be logged or echoed: any run of 8+ digits becomes
// "••••" plus its last 4 digits. The advisor NEVER logs raw member text;
// this is the defence-in-depth for any diagnostic path.
func Redact(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] >= '0' && s[i] <= '9' {
			j := i
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			run := s[i:j]
			if len(run) >= 8 {
				b.WriteString("••••" + run[len(run)-4:])
			} else {
				b.WriteString(run)
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// normalizeLang maps any NLU language output onto a served language,
// defaulting to English.
func normalizeLang(lang string) string {
	if validLang(lang) {
		return lang
	}
	return "en"
}

func validLang(lang string) bool {
	switch lang {
	case "en", "pcm", "yo", "ha", "ig":
		return true
	}
	return false
}
