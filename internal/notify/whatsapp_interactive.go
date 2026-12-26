// whatsapp_interactive.go: builders for Meta WhatsApp Cloud API
// "interactive" message payloads (INT-07) — reply buttons (<=3) and list
// messages (<=10 rows) — plus their plain-text fallback for feature phones
// and PII masking helpers for member-facing copy.
//
// The builders are schema-reviewed against the Cloud API v21 message
// schema (developers.facebook.com/docs/whatsapp/cloud-api/messages
// /interactive-messages) and Validate() enforces the hard limits Meta
// rejects on send, so callers fail fast instead of shipping 400s.
package notify

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Cloud API schema limits for interactive messages.
const (
	WAMaxBodyRunes       = 1024 // interactive body text
	WAMaxFooterRunes     = 60   // interactive footer text
	WAMaxButtons         = 3    // reply buttons per message
	WAMaxButtonTitleRun  = 20   // button title
	WAMaxListRows        = 10   // total list rows across sections
	WAMaxRowTitleRunes   = 24   // list row title
	WAMaxRowDescRunes    = 72   // list row description
	WAMaxSectionTitleRun = 24   // list section title
	WAMaxIDRunes         = 256  // button/row reply id
	WAMaxCTARunes        = 20   // list message CTA button label
)

// Interactive kinds supported by the Cloud API.
const (
	WAKindButtons = "button"
	WAKindList    = "list"
)

// WAButton is one reply button in an interactive "button" message.
type WAButton struct {
	ID    string // opaque reply id echoed back in the webhook (<=256 chars)
	Title string // member-facing label (<=20 chars)
}

// WARow is one row in an interactive "list" message.
type WARow struct {
	ID          string // opaque reply id echoed back in the webhook
	Title       string // row title (<=24 chars)
	Description string // optional supporting line (<=72 chars)
}

// WASection groups rows in a list message.
type WASection struct {
	Title string // optional when the list has a single section
	Rows  []WARow
}

// WAInteractive is a provider-agnostic model of a Cloud API interactive
// message. Build with ReplyButtons or ListMessage, check with Validate,
// send with Payload, and degrade with TextFallback.
type WAInteractive struct {
	Kind     string      // WAKindButtons | WAKindList
	Body     string      // main message text (<=1024 chars)
	Footer   string      // optional footer (<=60 chars)
	Buttons  []WAButton  // Kind=button: 1..3 buttons
	CTA      string      // Kind=list: label of the list-opening button (<=20 chars)
	Sections []WASection // Kind=list: 1..10 rows total
}

// ReplyButtons builds an interactive message with 1..3 reply buttons.
func ReplyButtons(body, footer string, buttons ...WAButton) WAInteractive {
	return WAInteractive{Kind: WAKindButtons, Body: body, Footer: footer, Buttons: buttons}
}

// ListMessage builds an interactive list message with a single untitled
// section (the common case; Meta requires a section title only when more
// than one section is present).
func ListMessage(body, footer, cta string, rows ...WARow) WAInteractive {
	return WAInteractive{
		Kind:     WAKindList,
		Body:     body,
		Footer:   footer,
		CTA:      cta,
		Sections: []WASection{{Rows: rows}},
	}
}

// Validate enforces the Cloud API schema limits. It returns the first
// violation found.
func (m WAInteractive) Validate() error {
	if strings.TrimSpace(m.Body) == "" {
		return fmt.Errorf("whatsapp interactive: body is required")
	}
	if utf8.RuneCountInString(m.Body) > WAMaxBodyRunes {
		return fmt.Errorf("whatsapp interactive: body exceeds %d chars", WAMaxBodyRunes)
	}
	if utf8.RuneCountInString(m.Footer) > WAMaxFooterRunes {
		return fmt.Errorf("whatsapp interactive: footer exceeds %d chars", WAMaxFooterRunes)
	}
	switch m.Kind {
	case WAKindButtons:
		if len(m.Buttons) == 0 || len(m.Buttons) > WAMaxButtons {
			return fmt.Errorf("whatsapp interactive: need 1..%d buttons, have %d", WAMaxButtons, len(m.Buttons))
		}
		seen := map[string]bool{}
		for _, b := range m.Buttons {
			if err := validateReplyID(b.ID, seen); err != nil {
				return err
			}
			if n := utf8.RuneCountInString(b.Title); n == 0 || n > WAMaxButtonTitleRun {
				return fmt.Errorf("whatsapp interactive: button title %q must be 1..%d chars", b.Title, WAMaxButtonTitleRun)
			}
		}
	case WAKindList:
		if n := utf8.RuneCountInString(m.CTA); n == 0 || n > WAMaxCTARunes {
			return fmt.Errorf("whatsapp interactive: list CTA %q must be 1..%d chars", m.CTA, WAMaxCTARunes)
		}
		rows := 0
		seen := map[string]bool{}
		for _, s := range m.Sections {
			if utf8.RuneCountInString(s.Title) > WAMaxSectionTitleRun {
				return fmt.Errorf("whatsapp interactive: section title %q exceeds %d chars", s.Title, WAMaxSectionTitleRun)
			}
			rows += len(s.Rows)
			for _, r := range s.Rows {
				if err := validateReplyID(r.ID, seen); err != nil {
					return err
				}
				if n := utf8.RuneCountInString(r.Title); n == 0 || n > WAMaxRowTitleRunes {
					return fmt.Errorf("whatsapp interactive: row title %q must be 1..%d chars", r.Title, WAMaxRowTitleRunes)
				}
				if utf8.RuneCountInString(r.Description) > WAMaxRowDescRunes {
					return fmt.Errorf("whatsapp interactive: row description %q exceeds %d chars", r.Description, WAMaxRowDescRunes)
				}
			}
		}
		if rows == 0 || rows > WAMaxListRows {
			return fmt.Errorf("whatsapp interactive: need 1..%d list rows, have %d", WAMaxListRows, rows)
		}
	default:
		return fmt.Errorf("whatsapp interactive: unknown kind %q", m.Kind)
	}
	return nil
}

// validateReplyID checks a button/row id for presence, length and
// uniqueness (Meta requires unique ids within one message).
func validateReplyID(id string, seen map[string]bool) error {
	if id == "" {
		return fmt.Errorf("whatsapp interactive: reply id is required")
	}
	if utf8.RuneCountInString(id) > WAMaxIDRunes {
		return fmt.Errorf("whatsapp interactive: reply id %q exceeds %d chars", id, WAMaxIDRunes)
	}
	if seen[id] {
		return fmt.Errorf("whatsapp interactive: duplicate reply id %q", id)
	}
	seen[id] = true
	return nil
}

// optionLabel returns the member-facing label of a button or row.
func (m WAInteractive) optionLabels() []string {
	var out []string
	if m.Kind == WAKindButtons {
		for _, b := range m.Buttons {
			out = append(out, b.Title)
		}
		return out
	}
	for _, s := range m.Sections {
		for _, r := range s.Rows {
			out = append(out, r.Title)
		}
	}
	return out
}

// TextFallback renders the interactive message as plain text for clients
// (or gateways) without interactive support: the body, a numbered option
// list mirroring the buttons/rows, and the footer. Typing the number must
// behave exactly like tapping the option — the conversation layer maps
// digits onto the same reply ids.
func (m WAInteractive) TextFallback() string {
	var b strings.Builder
	b.WriteString(m.Body)
	labels := m.optionLabels()
	if len(labels) > 0 {
		b.WriteString("\n\n")
		for i, l := range labels {
			fmt.Fprintf(&b, "%d. %s\n", i+1, l)
		}
	}
	if m.Footer != "" {
		b.WriteString("\n" + m.Footer)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Payload renders the message as the exact Cloud API request body for
// POST /{phone-number-id}/messages (messaging_product=whatsapp,
// type=interactive). The map marshals with encoding/json.
func (m WAInteractive) Payload(to string) map[string]any {
	action := map[string]any{}
	switch m.Kind {
	case WAKindButtons:
		btns := make([]map[string]any, 0, len(m.Buttons))
		for _, b := range m.Buttons {
			btns = append(btns, map[string]any{
				"type":  "reply",
				"reply": map[string]any{"id": b.ID, "title": b.Title},
			})
		}
		action["buttons"] = btns
	case WAKindList:
		action["button"] = m.CTA
		sections := make([]map[string]any, 0, len(m.Sections))
		for _, s := range m.Sections {
			rows := make([]map[string]any, 0, len(s.Rows))
			for _, r := range s.Rows {
				row := map[string]any{"id": r.ID, "title": r.Title}
				if r.Description != "" {
					row["description"] = r.Description
				}
				rows = append(rows, row)
			}
			sec := map[string]any{"rows": rows}
			if s.Title != "" {
				sec["title"] = s.Title
			}
			sections = append(sections, sec)
		}
		action["sections"] = sections
	}
	interactive := map[string]any{
		"type":   m.Kind,
		"body":   map[string]any{"text": m.Body},
		"action": action,
	}
	if m.Footer != "" {
		interactive["footer"] = map[string]any{"text": m.Footer}
	}
	return map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                to,
		"type":              "interactive",
		"interactive":       interactive,
	}
}

// MaskPIN masks an RSA PIN (or similar identifier) for member-facing
// output, keeping only the last 3 characters visible per the platform PII
// rule (NFR-20/BR-09 copy discipline). Inputs of 3 characters or fewer are
// fully masked.
func MaskPIN(pin string) string {
	r := []rune(strings.TrimSpace(pin))
	if len(r) <= 3 {
		return "***"
	}
	return strings.Repeat("*", len(r)-3) + string(r[len(r)-3:])
}
