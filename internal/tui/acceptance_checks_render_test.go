package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

func renderDetailText(req *domain.Request) string {
	cur := ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID:   req.ID,
			ProjectName: "form-app",
			Loaded:      true,
			Request:     req,
		},
	}
	st := &State{Views: []ViewFrame{cur}}
	lines := renderRequestDetailBody(st, &st.Views[0], 120, 60, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	var out strings.Builder
	for _, l := range lines {
		out.WriteString(l.text)
		out.WriteByte('\n')
	}
	return out.String()
}

// Observable failure: removing acceptance check rendering from the public
// request detail screen must fail this test, and an in_progress request with
// checks_waived must never be labeled as closed.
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
	out := renderDetailText(req)
	for _, want := range []string{
		"Приёмка (v1): обязательные проверки не пройдены",
		"[artifact] js_bundle: failed — required JS bundle missing",
		"[browser] browser_form: waived — waived by owner (pilot): verified manually",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("TUI request detail screen missing %q:\n%s", want, out)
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
	waivedOut := renderDetailText(inProgressWaived)
	if !strings.Contains(waivedOut, "Приёмка (v1): проверки: исключение владельца (waiver)") {
		t.Fatalf("TUI request detail screen missing waiver label:\n%s", waivedOut)
	}
	if strings.Contains(waivedOut, "закрыто") {
		t.Fatalf("in_progress request with checks_waived must not be labeled as closed:\n%s", waivedOut)
	}
}
