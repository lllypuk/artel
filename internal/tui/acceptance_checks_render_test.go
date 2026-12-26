package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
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

// Observable failure (bugs+impl-2): Attention detail must preserve Overview
// acceptance-check diagnostics across live refresh (never downgrading to a
// generic assignment_blocked or an older failed review), select the acceptance
// check notice, and confirm the blocker in the listed live request view without
// an uncertainty warning.
func TestTUIAttentionDetailAndLiveViewPreserveAcceptanceCheckBlocker(t *testing.T) {
	accTime := "2026-12-26T12:05:00Z"
	oldRevTime := "2026-12-26T12:00:00Z"
	sr := "bwrap unavailable"
	elapsed := int64(60_000)

	item := AttentionItem{
		Key:         "blk:req-1:coordinator",
		Kind:        AttentionBlocker,
		ProjectID:   "proj-1",
		RequestID:   "req-1",
		Participant: domain.Coordinator,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		BlockerKind: blockerKindRU("acceptance_check_unavailable"),
		Since:       accTime,
		ElapsedMS:   &elapsed,
		Blocker:     &store.LiveBlocker{Kind: "acceptance_check_unavailable", StopReason: &sr},
	}

	// Generic live blocker without ACP metadata must NOT overwrite acceptance_check metadata.
	applyLiveBlockerRefresh(&item, store.LiveBlockedItem{
		ProjectID:   "proj-1",
		RequestID:   "req-1",
		Participant: domain.Coordinator,
		Blocker:     store.LiveBlocker{Kind: "assignment_blocked"},
	}, "")
	if item.BlockSource != domain.RequestBlockSourceAcceptanceCheck || item.Since != accTime || item.BlockerKind != blockerKindRU("acceptance_check_unavailable") {
		t.Fatalf("generic live refresh clobbered acceptance_check metadata: %+v", item)
	}

	// Target resolution must stay acceptance_check even when an older failed review exists.
	oldRev := &domain.RequestReview{
		ID:         "rev-old",
		State:      domain.RequestReviewFailed,
		FinishedAt: oldRevTime,
	}
	src, revID := resolveBlockerTarget(domain.Coordinator, item.BlockSource, item.Since, nil, oldRev, false)
	if src != domain.RequestBlockSourceAcceptanceCheck || revID != "" {
		t.Fatalf("resolveBlockerTarget misattributed acceptance_check to %q (%q)", src, revID)
	}

	// Channel notice selection must pick the acceptance-check notice, not the older review notice.
	msgs := []domain.ChannelMessage{
		{Author: "arteld", CreatedAt: oldRevTime, Text: "Request review round 1 failed (rev-old)"},
		{Author: "arteld", CreatedAt: accTime, Text: "Required acceptance checks blocked on aaaaaaaa (attempt 1): browser_b (unavailable)."},
	}
	notice := latestArteldNotice(msgs, domain.Coordinator, "", domain.RequestBlockSourceAcceptanceCheck, accTime, "")
	if !strings.Contains(notice, "Required acceptance checks blocked") {
		t.Fatalf("latestArteldNotice missed acceptance_check notice: %q", notice)
	}

	// Listed request live view confirms the blocker without showing the uncertainty warning.
	liveSince := accTime
	detail := &RequestDetail{
		RequestID: "req-1",
		Loaded:    true,
		Request:   &domain.Request{ID: "req-1", ProjectID: "proj-1", State: "in_progress"},
		Metrics: &store.RequestMetricsReport{
			Live: store.LiveMetrics{
				Blocked: []store.LiveBlockedItem{{
					ProjectID:    "proj-1",
					RequestID:    "req-1",
					Participant:  domain.Coordinator,
					Role:         domain.Coordinator,
					BlockedSince: &liveSince,
					ElapsedMS:    &elapsed,
					Blocker:      store.LiveBlocker{Kind: "acceptance_check_unavailable", StopReason: &sr},
				}},
			},
		},
	}
	populateRequestBlockerNotices(detail, msgs, "")
	if len(detail.BlockerNotices) != 1 || detail.BlockerNotices[0].BlockSource != domain.RequestBlockSourceAcceptanceCheck || !strings.Contains(detail.BlockerNotices[0].Notice, "Required acceptance checks blocked") {
		t.Fatalf("populateRequestBlockerNotices missed acceptance_check notice: %+v", detail.BlockerNotices)
	}
	st := &State{
		Snapshot: OverviewSnapshot{
			Attention: []AttentionItem{item},
		},
	}
	row := RequestRow{ProjectID: "proj-1", RequestID: "req-1", ActiveBlockers: 1}
	lines := appendRequestConfirmedWaits(nil, st, detail, row, 120, false)
	var rendered strings.Builder
	for _, l := range lines {
		rendered.WriteString(l.text)
		rendered.WriteByte('\n')
	}
	out := rendered.String()
	if !strings.Contains(out, "Блокировка:") || !strings.Contains(out, "приёмка: проверяющий недоступен") {
		t.Fatalf("listed live view missing acceptance_check blocker:\n%s", out)
	}
	if strings.Contains(out, "не подтвержд") || strings.Contains(out, "Не удалось подтвердить") {
		t.Fatalf("listed live view showed unexpected uncertainty warning:\n%s", out)
	}
}
