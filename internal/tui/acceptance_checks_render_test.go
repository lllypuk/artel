package tui

import (
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
)

func TestRenderRequestDetailShowsAcceptanceCheckStatusAndReasons(t *testing.T) {
	req := &domain.Request{
		ID:        "11111111-1111-4111-8111-111111111111",
		ProjectID: "22222222-2222-4222-8222-222222222222",
		Goal:      "Form with required checks",
		State:     "in_progress",
		AcceptanceCriteria: &domain.RequestAcceptanceCriteria{
			Version: 1,
			Checks: []domain.AcceptanceCheckSpec{
				{ID: "js_bundle", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "art_js"},
				{ID: "browser_form", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "br_form"},
			},
		},
		AcceptanceStatus: domain.AcceptanceStatusChecksFailed,
		AcceptanceChecks: []domain.AcceptanceCheckOutcome{
			{CheckID: "js_bundle", Kind: domain.AcceptanceCheckKindArtifact, Status: "failed", Summary: "required JS bundle missing"},
			{CheckID: "browser_form", Kind: domain.AcceptanceCheckKindBrowser, Status: "waived", Summary: "waived by owner (pilot): verified manually"},
		},
	}
	lines := appendRequestAcceptanceLines(nil, req, "")
	var joined strings.Builder
	for _, l := range lines {
		joined.WriteString(l.text)
		joined.WriteByte('\n')
	}
	out := joined.String()
	for _, want := range []string{
		"Приёмка (v1): обязательные проверки не пройдены",
		"[artifact] js_bundle: failed — required JS bundle missing",
		"[browser] browser_form: waived — waived by owner (pilot): verified manually",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("TUI acceptance lines missing %q:\n%s", want, out)
		}
	}

	inProgressWaived := &domain.Request{
		ID:        "11111111-1111-4111-8111-111111111111",
		ProjectID: "22222222-2222-4222-8222-222222222222",
		Goal:      "Waived before close",
		State:     "in_progress",
		AcceptanceCriteria: &domain.RequestAcceptanceCriteria{
			Version: 1,
			Checks: []domain.AcceptanceCheckSpec{
				{ID: "browser_form", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "br_form"},
			},
		},
		AcceptanceStatus: domain.AcceptanceStatusChecksWaived,
		AcceptanceChecks: []domain.AcceptanceCheckOutcome{
			{CheckID: "browser_form", Kind: domain.AcceptanceCheckKindBrowser, Status: "waived", Summary: "waived by owner (pilot): verified manually"},
		},
	}
	waivedLines := appendRequestAcceptanceLines(nil, inProgressWaived, "")
	var waivedOut strings.Builder
	for _, l := range waivedLines {
		waivedOut.WriteString(l.text)
		waivedOut.WriteByte('\n')
	}
	if !strings.Contains(waivedOut.String(), "Приёмка (v1): проверки: исключение владельца (waiver)") {
		t.Fatalf("TUI waived lines missing waiver label:\n%s", waivedOut.String())
	}
	if strings.Contains(waivedOut.String(), "закрыто") {
		t.Fatalf("in_progress request with checks_waived must not be labeled as closed:\n%s", waivedOut.String())
	}
}
