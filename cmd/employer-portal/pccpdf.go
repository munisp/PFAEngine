package main

// Wave 13 Track G: rendered PDF download of the Wave-12 PCC evidence
// pack. The JSON pack stays the machine-readable deliverable; this route
// renders the same pack (application summary, remittance findings,
// PRA s.4(5) group-life section, review trail, and a SHA-256 pack hash
// for tamper evidence) as a printable document for the PenCom file.
//
// The renderer follows the repo's existing zero-dependency approach
// (internal/statement/pdf.go): a hand-rolled single-font PDF writer, here
// extended to one page per ~50 content lines (multi-page packs). No new
// module dependencies.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/pcc"
)

// pccPackPDF handles GET /v1/employers/{id}/pcc/applications/{appId}/
// pack.pdf — the staff-gated rendered evidence pack (content-type
// application/pdf).
func pccPackPDF(w http.ResponseWriter, r *http.Request) {
	emp, ok := pccEmployer(w, r)
	if !ok {
		return
	}
	if _, ok := pccActor(w, r); !ok {
		return
	}
	tenant := appx.TenantOf(r)
	pccRestore(r.Context(), tenant)
	app, found := pccEngine.Get(tenant, appx.Path(r, "appId"))
	if !found || app.EmployerID != emp.ID {
		appx.Err(w, 404, "NOT_FOUND", errS("application not found"))
		return
	}
	pdf := renderPCCPackPDF(app)
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="pcc-pack-%s.pdf"`, app.ID))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdf)
}

// pccPackLines renders the pack sections as printable lines.
func pccPackLines(app pcc.Application) []string {
	moneyLine := func(label string, k money.Kobo) string {
		return fmt.Sprintf("%-38s NGN %s", label+":", k.Naira())
	}
	boolLine := func(label string, b bool) string {
		v := "NO"
		if b {
			v = "YES"
		}
		return fmt.Sprintf("%-38s %s", label+":", v)
	}
	ts := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.UTC().Format("2006-01-02 15:04 UTC")
	}

	lines := []string{
		"PenCom Pension Clearance Certificate (PCC) - Evidence Pack",
		"PFA-as-a-Service - employer remittance + PRA 2014 s.4(5) group life attestation",
		"",
		"== Application summary ==",
		fmt.Sprintf("%-38s %s", "Application ID:", app.ID),
		fmt.Sprintf("%-38s %s", "Employer ID:", app.EmployerID),
		fmt.Sprintf("%-38s %d", "Period year:", app.PeriodYear),
		fmt.Sprintf("%-38s %s", "Status:", app.Status),
		boolLine("Contributions clear", app.ContributionsClear),
		boolLine("Group life valid (PRA s.4(5))", app.GroupLifeValid),
		moneyLine("Penalties outstanding", app.PenaltiesOutstanding),
		fmt.Sprintf("%-38s %s", "Created:", app.CreatedAt.UTC().Format("2006-01-02 15:04 UTC")),
		fmt.Sprintf("%-38s %s", "Last updated:", app.UpdatedAt.UTC().Format("2006-01-02 15:04 UTC")),
		"",
	}

	if ev := app.Evidence; ev != nil {
		lines = append(lines,
			"== Remittance findings (PRA s.11 penalty ledger) ==",
			fmt.Sprintf("%-38s %s", "Source:", ev.Remittance.Source),
			fmt.Sprintf("%-38s %d", "Outstanding penalty charges:", ev.Remittance.OutstandingPenaltyCharges),
			moneyLine("Penalties outstanding", ev.Remittance.PenaltiesOutstandingKobo),
			fmt.Sprintf("%-38s %d", "Periods with arrears:", ev.Remittance.PeriodsWithArrears),
			boolLine("Remittance record clear", ev.Remittance.Clear),
			"",
			"== Group life cover (PRA 2014 s.4(5)) ==",
			fmt.Sprintf("%-38s %s", "Source:", ev.GroupLife.Source),
			boolLine("Cover valid", ev.GroupLife.Valid),
		)
		if ev.GroupLife.Detail != "" {
			lines = append(lines, fmt.Sprintf("%-38s %s", "Detail:", ev.GroupLife.Detail))
		}
		lines = append(lines, "")
		if len(ev.Findings) > 0 {
			lines = append(lines, "== Findings ==")
			for _, f := range ev.Findings {
				lines = append(lines, " - "+f)
			}
			lines = append(lines, "")
		}
		lines = append(lines, fmt.Sprintf("Pack generated: %s (period year %d)",
			ev.GeneratedAt.UTC().Format("2006-01-02 15:04 UTC"), ev.PeriodYear), "")
	} else {
		lines = append(lines, "== Evidence pack not yet generated (refresh required) ==", "")
	}

	lines = append(lines,
		"== Review trail (dual control) ==",
		fmt.Sprintf("%-38s %s", "Submitted by:", orDash(app.SubmittedBy)),
		fmt.Sprintf("%-38s %s", "Submitted at:", ts(app.SubmittedAt)),
		fmt.Sprintf("%-38s %s", "Reviewed by:", orDash(app.ReviewedBy)),
		fmt.Sprintf("%-38s %s", "Reviewed at:", ts(app.ReviewedAt)),
		fmt.Sprintf("%-38s %s", "Certificate ref:", orDash(app.CertRef)),
		fmt.Sprintf("%-38s %s", "Issued at:", ts(app.IssuedAt)),
		fmt.Sprintf("%-38s %s", "Expires (1y validity):", ts(app.ExpiresAt)),
	)
	if app.Notes != "" {
		lines = append(lines, fmt.Sprintf("%-38s %s", "Reviewer notes:", app.Notes))
	}
	lines = append(lines, "")

	// Tamper evidence: SHA-256 over the canonical JSON pack.
	h := sha256.Sum256(pccPackHashPayload(app))
	lines = append(lines,
		"== Pack integrity ==",
		"SHA-256 (JSON pack):",
		hex.EncodeToString(h[:]),
	)
	return lines
}

// pccPackHashPayload is the canonical payload the pack hash commits to:
// the application as served over the JSON API.
func pccPackHashPayload(app pcc.Application) []byte {
	b, err := json.Marshal(app)
	if err != nil {
		return []byte(app.ID)
	}
	return b
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// renderPCCPackPDF renders the pack lines into a multi-page A4 PDF
// (Helvetica, one content stream per page), following the hand-rolled
// zero-dependency approach of internal/statement/pdf.go.
func renderPCCPackPDF(app pcc.Application) []byte {
	const (
		maxLinesPerPage = 50
		topY, lineH     = 780, 14
	)
	lines := pccPackLines(app)
	var pages [][]string
	for len(lines) > 0 {
		n := maxLinesPerPage
		if len(lines) < n {
			n = len(lines)
		}
		pages = append(pages, lines[:n])
		lines = lines[n:]
	}
	if len(pages) == 0 {
		pages = [][]string{{}}
	}

	// Object layout: 1 catalog, 2 pages, then per page i: (3+2i) page,
	// (4+2i) content; font is the last object.
	fontObj := 3 + 2*len(pages)

	var doc bytes.Buffer
	var offsets []int
	write := func(s string) {
		offsets = append(offsets, doc.Len())
		doc.WriteString(s)
	}
	doc.WriteString("%PDF-1.4\n")

	// Page-tree kids.
	var kids strings.Builder
	for i := range pages {
		fmt.Fprintf(&kids, "%d 0 R ", 3+2*i)
	}

	var contents []string
	for _, page := range pages {
		var c strings.Builder
		y := topY
		for _, ln := range page {
			fmt.Fprintf(&c, "BT /F1 9 Tf 50 %d Td (%s) Tj ET\n", y, pccPDFEscape(ln))
			y -= lineH
		}
		contents = append(contents, c.String())
	}

	write("1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n")
	write(fmt.Sprintf("2 0 obj<</Type/Pages/Kids[%s]/Count %d>>endobj\n", strings.TrimSpace(kids.String()), len(pages)))
	for i, c := range contents {
		write(fmt.Sprintf("%d 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]/Resources<</Font<</F1 %d 0 R>>>>/Contents %d 0 R>>endobj\n", 3+2*i, fontObj, 4+2*i))
		write(fmt.Sprintf("%d 0 obj<</Length %d>>stream\n%sendstream endobj\n", 4+2*i, len(c), c))
	}
	write(fmt.Sprintf("%d 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj\n", fontObj))

	xrefPos := doc.Len()
	fmt.Fprintf(&doc, "xref\n0 %d\n0000000000 65535 f \n", fontObj+1)
	for _, off := range offsets[1:] {
		fmt.Fprintf(&doc, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&doc, "trailer<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF", fontObj+1, xrefPos)
	return doc.Bytes()
}

// pccPDFEscape escapes a line for a PDF literal string (mirrors
// internal/statement's pdfEscape).
func pccPDFEscape(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '(' || c == ')' || c == '\\' {
			out = append(out, '\\')
		}
		if c < 32 || c > 126 {
			c = '?'
		}
		out = append(out, c)
	}
	return string(out)
}
