package notify

// Interactive payload tests (Cloud API schema review, INT-07): the
// builders must emit the exact request shape Meta documents for
// type=interactive, Validate must catch every limit Meta rejects on send,
// the text fallback must mirror the options 1:1 for feature phones, and
// MaskPIN must never reveal more than the last 3 characters.

import (
	"encoding/json"
	"strings"
	"testing"
)

// payloadMap marshals Payload(to) through JSON (exactly what the wire
// send does) and returns the decoded map for shape assertions.
func payloadMap(t *testing.T, m WAInteractive, to string) map[string]any {
	t.Helper()
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	b, err := json.Marshal(m.Payload(to))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReplyButtonsPayloadShape(t *testing.T) {
	m := ReplyButtons("Your RSA balance is on your statement.", "Reply 0 for menu",
		WAButton{ID: "j:projection", Title: "See my growth"},
		WAButton{ID: "j:topup", Title: "Top up"},
		WAButton{ID: "wa:menu", Title: "Main menu"},
	)
	out := payloadMap(t, m, "2348030000000")

	if out["messaging_product"] != "whatsapp" || out["recipient_type"] != "individual" {
		t.Fatalf("envelope = %v", out)
	}
	if out["to"] != "2348030000000" || out["type"] != "interactive" {
		t.Fatalf("to/type = %v", out)
	}
	iv := out["interactive"].(map[string]any)
	if iv["type"] != "button" {
		t.Fatalf("interactive.type = %v", iv["type"])
	}
	if body := iv["body"].(map[string]any)["text"]; body != m.Body {
		t.Fatalf("body = %v", body)
	}
	if footer := iv["footer"].(map[string]any)["text"]; footer != "Reply 0 for menu" {
		t.Fatalf("footer = %v", footer)
	}
	btns := iv["action"].(map[string]any)["buttons"].([]any)
	if len(btns) != 3 {
		t.Fatalf("buttons = %d, want 3", len(btns))
	}
	first := btns[0].(map[string]any)
	if first["type"] != "reply" {
		t.Fatalf("button type = %v", first["type"])
	}
	reply := first["reply"].(map[string]any)
	if reply["id"] != "j:projection" || reply["title"] != "See my growth" {
		t.Fatalf("reply = %v", reply)
	}
}

func TestListMessagePayloadShape(t *testing.T) {
	m := ListMessage("What would you like to do?", "Reply 0 or MENU anytime.", "View options",
		WARow{ID: "j:balance", Title: "My RSA balance", Description: "See what is in your RSA today"},
		WARow{ID: "j:support", Title: "Support", Description: "Talk to a real person"},
	)
	out := payloadMap(t, m, "2348030000000")

	iv := out["interactive"].(map[string]any)
	if iv["type"] != "list" {
		t.Fatalf("interactive.type = %v", iv["type"])
	}
	action := iv["action"].(map[string]any)
	if action["button"] != "View options" {
		t.Fatalf("list CTA = %v", action["button"])
	}
	sections := action["sections"].([]any)
	if len(sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(sections))
	}
	rows := sections[0].(map[string]any)["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	row := rows[0].(map[string]any)
	if row["id"] != "j:balance" || row["title"] != "My RSA balance" ||
		row["description"] != "See what is in your RSA today" {
		t.Fatalf("row = %v", row)
	}
}

func TestValidateLimits(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	rows := func(n int) []WARow {
		out := make([]WARow, n)
		for i := range out {
			out[i] = WARow{ID: string(rune('a' + i)), Title: "Row"}
		}
		return out
	}
	cases := []struct {
		name string
		msg  WAInteractive
		ok   bool
	}{
		{"buttons ok", ReplyButtons("b", "", WAButton{ID: "1", Title: "One"}), true},
		{"empty body", ReplyButtons("", "", WAButton{ID: "1", Title: "One"}), false},
		{"body too long", ReplyButtons(long(WAMaxBodyRunes+1), "", WAButton{ID: "1", Title: "One"}), false},
		{"footer too long", ReplyButtons("b", long(WAMaxFooterRunes+1), WAButton{ID: "1", Title: "One"}), false},
		{"no buttons", ReplyButtons("b", ""), false},
		{"four buttons", ReplyButtons("b", "",
			WAButton{ID: "1", Title: "a"}, WAButton{ID: "2", Title: "b"},
			WAButton{ID: "3", Title: "c"}, WAButton{ID: "4", Title: "d"}), false},
		{"button title too long", ReplyButtons("b", "", WAButton{ID: "1", Title: long(WAMaxButtonTitleRun + 1)}), false},
		{"duplicate button ids", ReplyButtons("b", "", WAButton{ID: "1", Title: "a"}, WAButton{ID: "1", Title: "b"}), false},
		{"empty button id", ReplyButtons("b", "", WAButton{ID: "", Title: "a"}), false},
		{"list ok", ListMessage("b", "", "Open", rows(10)...), true},
		{"eleven rows", ListMessage("b", "", "Open", rows(11)...), false},
		{"zero rows", ListMessage("b", "", "Open"), false},
		{"cta too long", ListMessage("b", "", long(WAMaxCTARunes+1), rows(1)...), false},
		{"row title too long", ListMessage("b", "", "Open",
			WARow{ID: "1", Title: long(WAMaxRowTitleRunes + 1)}), false},
		{"row desc too long", ListMessage("b", "", "Open",
			WARow{ID: "1", Title: "Row", Description: long(WAMaxRowDescRunes + 1)}), false},
		{"section title too long", WAInteractive{Kind: WAKindList, Body: "b", CTA: "Open",
			Sections: []WASection{{Title: long(WAMaxSectionTitleRun + 1), Rows: rows(1)}}}, false},
		{"unknown kind", WAInteractive{Kind: "carousel", Body: "b"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.msg.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestTextFallbackMirrorsOptions(t *testing.T) {
	m := ReplyButtons("Body text.", "Footer line.",
		WAButton{ID: "j:projection", Title: "See my growth"},
		WAButton{ID: "wa:menu", Title: "Main menu"},
	)
	fb := m.TextFallback()
	for _, want := range []string{"Body text.", "1. See my growth", "2. Main menu", "Footer line."} {
		if !strings.Contains(fb, want) {
			t.Errorf("fallback %q missing %q", fb, want)
		}
	}

	l := ListMessage("Menu body.", "", "View options",
		WARow{ID: "j:balance", Title: "My RSA balance"},
		WARow{ID: "j:support", Title: "Support"},
	)
	fb = l.TextFallback()
	for _, want := range []string{"Menu body.", "1. My RSA balance", "2. Support"} {
		if !strings.Contains(fb, want) {
			t.Errorf("list fallback %q missing %q", fb, want)
		}
	}
}

func TestMaskPIN(t *testing.T) {
	cases := map[string]string{
		"PEN100200300": "*********300", // RSA PIN: last 3 only
		"1234":         "*234",
		"123":          "***",
		"12":           "***",
		"":             "***",
	}
	for in, want := range cases {
		if got := MaskPIN(in); got != want {
			t.Errorf("MaskPIN(%q) = %q, want %q", in, got, want)
		}
	}
}
