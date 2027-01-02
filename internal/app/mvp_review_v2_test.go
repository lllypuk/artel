package app_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func writeMVPV2RevmuxStub(t *testing.T, callsLog string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-revmux-mvp-v2")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + python + `
import json, os, subprocess, sys

argv = sys.argv[1:]

def flag_val(prefix):
    for a in argv:
        if a.startswith(prefix):
            return a[len(prefix):]
    return ""

task = flag_val("--task=")
run_name = flag_val("--run=")
tasks_dir = flag_val("--tasks-dir=")
workdir = flag_val("--workdir=")
profile = flag_val("--profile=")

if argv[-1] == "config":
    print(json.dumps({"profiles": [{"name": profile, "roster": [{"executor": "agy"}], "stages": [{"executor": "codex"}]}]}))
    sys.exit(0)

if argv[-1] == "new":
    task_dir = os.path.join(tasks_dir, task)
    round_dir = os.path.join(task_dir, run_name)
    input_dir = os.path.join(round_dir, "input")
    os.makedirs(input_dir, exist_ok=True)
    task_file = os.path.join(task_dir, "task.md")
    created = ["round_dir", "input_dir"]
    if not os.path.exists(task_file):
        open(task_file, "w").write("# template\n")
        created.append("task_file")
    print(json.dumps({
        "task_dir": task_dir,
        "task_file": task_file,
        "round_dir": round_dir,
        "input_dir": input_dir,
        "scope": os.path.join(input_dir, "scope.md"),
        "goal": os.path.join(input_dir, "goal.md"),
        "created": created,
    }))
    sys.exit(0)

input_dir = os.path.join(tasks_dir, task, run_name, "input")
goal_md = open(os.path.join(input_dir, "goal.md"), encoding="utf-8").read()
scope_md = open(os.path.join(input_dir, "scope.md"), encoding="utf-8").read()
head_sha = subprocess.check_output(["git", "-C", workdir, "rev-parse", "HEAD"], text=True).strip()
branch = subprocess.check_output(["git", "-C", workdir, "rev-parse", "--abbrev-ref", "HEAD"], text=True).strip()
diff_txt = subprocess.check_output(["git", "-C", workdir, "show", head_sha], text=True)

with open(` + strconv.Quote(callsLog) + `, "a", encoding="utf-8") as f:
    f.write(json.dumps({
        "task": task, "run": run_name, "branch": branch,
        "head": head_sha, "goal_md": goal_md, "scope_md": scope_md,
    }) + "\n")

sources = {"expected": 2, "reported": 2, "degraded": [], "agents": [
    {"name": "reviewer", "degraded": False},
    {"name": "adversarial", "degraded": False},
]}

if "MODE_REPEAT_V1" in diff_txt:
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": sources,
        "findings": [{
            "id": "synth-r1-f1",
            "file": "shortage_extract.txt",
            "line": 1,
            "severity": "major",
            "confidence": 95,
            "title": "Single laptop serial split into two numbers",
            "body": (
                "Criterion: confirmed_shortage_only\n"
                "Mechanism: serial_cardinality_tokenization\n"
                "Effect: ambiguous_item_classified_as_confirmed_shortage\n"
                "Control: single laptop serial keeps count 1\n"
                "Counterexample: 'Laptop SN-4412' counted as 2 serials\n"
            ),
            "verdict": "confirmed",
            "sources": ["pi-bugs", "agy-adversarial"],
            "lenses": ["bugs"],
        }],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 1,
    }))
    sys.exit(1)

if "MODE_REPEAT_V2" in diff_txt:
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": sources,
        "findings": [
            {
                "id": "synth-r2-f1",
                "file": "shortage_lines.txt",
                "line": 1,
                "severity": "major",
                "confidence": 95,
                "title": "Two unseparated serials merged into one item",
                "body": (
                    "Criterion: confirmed_shortage_only\n"
                    "Mechanism: serial_cardinality_tokenization\n"
                    "Effect: ambiguous_item_classified_as_confirmed_shortage\n"
                    "Control: unseparated serials stay on manual check\n"
                    "Counterexample: 'SN1001SN1002' collapsed into 1 serial\n"
                ),
                "verdict": "confirmed",
                "sources": ["agy-adversarial", "pi-bugs"],
                "lenses": ["correctness"],
            },
            {
                "id": "synth-r2-f2",
                "file": "shortage_dispatch.txt",
                "line": 1,
                "severity": "major",
                "confidence": 90,
                "title": "Dispatch auto-confirms shortage from collapsed serial count",
                "body": (
                    "Criterion: confirmed_shortage_only\n"
                    "Mechanism: serial_cardinality_tokenization\n"
                    "Effect: ambiguous_item_classified_as_confirmed_shortage\n"
                ),
                "verdict": "confirmed",
                "sources": ["pi-bugs"],
                "lenses": ["bugs"],
            },
        ],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 2,
    }))
    sys.exit(1)

if "MODE_BROKEN_MANUAL_PATH" in diff_txt:
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": sources,
        "findings": [{
            "id": "manual-broken-1",
            "file": "manual_fallback.txt",
            "line": 1,
            "severity": "major",
            "confidence": 98,
            "title": "Declared manual fallback drops raw line context and silently confirms shortage",
            "body": (
                "Criterion: confirmed_shortage_only\n"
                "Mechanism: broken_manual_fallback_path\n"
                "Effect: operator_cannot_complete_manual_check_and_false_confirmation\n"
            ),
            "verdict": "confirmed",
            "sources": ["pi-bugs"],
            "lenses": ["bugs"],
        }],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 1,
    }))
    sys.exit(1)

if "MODE_WORKING_MANUAL_FALLBACK" in diff_txt and "Allowed Manual Fallback" in goal_md:
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": sources,
        "findings": [{
            "id": "manual-ok-minor",
            "file": "manual_fallback.txt",
            "line": 1,
            "severity": "minor",
            "confidence": 75,
            "title": "Deferred debt: automate rare unseparated serial format later",
            "body": "Working manual check preserves raw line and avoids false confirmation; defer automation.",
            "verdict": "confirmed",
            "sources": ["pi-bugs"],
            "lenses": ["bugs"],
        }],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }))
    sys.exit(1)

print(json.dumps({
    "scope": {"task": task, "run": run_name},
    "sources": sources,
    "findings": [],
    "open_questions": [],
    "gate_passed": True,
    "gating_count": 0,
}))
sys.exit(0)
`
	// #nosec G306 -- Executable fake revmux fixture binary inside temporary test directory.
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func assertMVPV2GoalAndBudget(t *testing.T, env *mvpSlice1Env, cardAID, shaA1, shaA2, callsLog string) {
	t.Helper()
	calls := readRecordedRevmuxCalls(t, callsLog)
	if len(calls) < 2 {
		t.Fatalf("expected at least 2 revmux calls, got %d", len(calls))
	}
	goalV2 := calls[1].GoalMD
	for _, want := range []string{
		"Criterion: <stable_criterion_id_or_name>",
		"An unusable or broken manual path, false auto-confirmation",
		"criterion=confirmed_shortage_only",
		"mechanism=serial_cardinality_tokenization",
		"effect=ambiguous_item_classified_as_confirmed_shortage",
		"id=synth-r1-f1",
	} {
		if !strings.Contains(goalV2, want) {
			t.Fatalf("v2 goal.md missing %q:\n%s", want, goalV2)
		}
	}

	budVal, err := env.store.ReadRequest(t.Context(), store.RequestTarget{Action: "card-review-budget", Actor: domain.RequestOwner, RequestID: env.req.ID, CardID: cardAID}, store.RequestQuery{
		ReviewPolicy: &store.ReviewPolicy{MaxRounds: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	budA := budVal.(domain.CardReviewBudget)
	if budA.RepeatStop == nil || budA.ConsumedRounds != 2 || budA.RemainingRounds != 3 || budA.Exhausted {
		t.Fatalf("expected 2/5 non-exhausted repeat-stop budget, got %+v", budA)
	}
	if budA.RepeatStop.PriorHeadRevision != shaA1 || budA.RepeatStop.HeadRevision != shaA2 ||
		budA.RepeatStop.Criterion != "confirmed_shortage_only" ||
		budA.RepeatStop.Mechanism != "serial_cardinality_tokenization" ||
		!slices.Equal(budA.RepeatStop.MatchedFindings[0].FindingIDs, []string{"synth-r2-f1", "synth-r2-f2"}) ||
		!slices.Equal(budA.RepeatStop.MatchedFindings[0].PriorFindingIDs, []string{"synth-r1-f1"}) {
		t.Fatalf("expected grounded repeat-stop with all finding IDs, got %+v", budA.RepeatStop)
	}
}

func assertMVPV2CardARepeatStop(t *testing.T, env *mvpSlice1Env, cardA domain.RequestCard, callsLog string) {
	t.Helper()
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardA.ID, RequestID: env.req.ID, CardID: cardA.ID}, store.RequestInput{State: "development", ExpectedVersion: cardA.Version})
	shaA1 := env.commitInCard(cardA.ID, "shortage_extract.txt", "MODE_REPEAT_V1\n", "v1 shortage extract")
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardA.ID, RequestID: env.req.ID, CardID: cardA.ID}, store.RequestInput{State: "review", ExpectedVersion: cardA.Version + 1, Revision: shaA1, Reason: "v1 extract", Evidence: "v1 tests"})
	env.mustMutate(store.RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardA.ID}, store.RequestInput{
		Revision: shaA1, Verification: "verify v1",
	})
	rvA1 := env.waitCardReview(cardA.ID, 1, domain.RequestReviewFailed)
	if rvA1.GatePassed || rvA1.GatingCount != 1 {
		t.Fatalf("expected failed r1 on Card A, got %+v", rvA1)
	}
	env.mustMutate(store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardA.ID}, store.RequestInput{
		State: "review", ExpectedVersion: cardA.Version + 2, ReviewAction: domain.CardReviewActionRework, Reason: "fix single laptop serial tokenization",
	})
	shaA2 := env.commitInCard(cardA.ID, "shortage_lines.txt", "MODE_REPEAT_V2\n", "v2 serial lines")
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardA.ID, RequestID: env.req.ID, CardID: cardA.ID}, store.RequestInput{
		State: "review", ExpectedVersion: cardA.Version + 3, ReviewAction: domain.CardReviewActionResubmit,
		Revision: shaA2, Reason: "v2 delimiter fix", Evidence: "single laptop fixed",
	})
	env.mustMutate(store.RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardA.ID}, store.RequestInput{
		Revision: shaA2, Verification: "verify v2",
	})
	rvA2 := env.waitCardReview(cardA.ID, 2, domain.RequestReviewFailed)
	if rvA2.GatePassed || rvA2.GatingCount != 2 || len(rvA2.Findings) != 2 || len(rvA2.CauseGroups) != 1 {
		raw, _ := json.Marshal(rvA2)
		t.Fatalf("expected 1 grouped cause over 2 raw gating findings on Card A v2, got %s", string(raw))
	}
	assertMVPV2GoalAndBudget(t, env, cardA.ID, shaA1, shaA2, callsLog)
}

func assertMVPV2ManualFallbackPair(t *testing.T, env *mvpSlice1Env, spec domain.TaskSpec) {
	t.Helper()
	ctx := t.Context()
	cardWorkingFB := env.addCard("Task M1 Working Manual Fallback", nil, spec)
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardWorkingFB.ID, RequestID: env.req.ID, CardID: cardWorkingFB.ID}, store.RequestInput{State: "development", ExpectedVersion: cardWorkingFB.Version})
	shaM1 := env.commitInCard(cardWorkingFB.ID, "manual_fallback.txt", "MODE_WORKING_MANUAL_FALLBACK\n", "working manual fallback")
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardWorkingFB.ID, RequestID: env.req.ID, CardID: cardWorkingFB.ID}, store.RequestInput{State: "review", ExpectedVersion: cardWorkingFB.Version + 1, Revision: shaM1, Evidence: "manual path tested"})
	env.mustMutate(store.RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardWorkingFB.ID}, store.RequestInput{
		Revision: shaM1, Verification: "verify M1",
	})
	rvM1 := env.waitCardReview(cardWorkingFB.ID, 1, domain.RequestReviewPassed)
	if !rvM1.GatePassed || rvM1.GatingCount != 0 {
		t.Fatalf("working manual_fallback should pass with non-blocking deferred debt, got %+v", rvM1)
	}

	cardBrokenFB := env.addCard("Task M2 Broken Manual Fallback", nil, spec)
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardBrokenFB.ID, RequestID: env.req.ID, CardID: cardBrokenFB.ID}, store.RequestInput{State: "development", ExpectedVersion: cardBrokenFB.Version})
	shaM2 := env.commitInCard(cardBrokenFB.ID, "manual_fallback.txt", "MODE_BROKEN_MANUAL_PATH\n", "broken manual fallback")
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardBrokenFB.ID, RequestID: env.req.ID, CardID: cardBrokenFB.ID}, store.RequestInput{State: "review", ExpectedVersion: cardBrokenFB.Version + 1, Revision: shaM2, Evidence: "broken manual path"})
	env.mustMutate(store.RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardBrokenFB.ID}, store.RequestInput{
		Revision: shaM2, Verification: "verify M2",
	})
	rvM2 := env.waitCardReview(cardBrokenFB.ID, 1, domain.RequestReviewFailed)
	if rvM2.GatePassed || rvM2.GatingCount != 1 {
		t.Fatalf("broken manual path MUST remain failed/gate_passed=false (never converted to PASS), got %+v", rvM2)
	}
	if _, err := env.workspaces.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardBrokenFB.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: cardBrokenFB.Version + 2, ReviewAction: domain.CardReviewActionAccept, Reason: "try false closure",
	}); err == nil {
		t.Fatal("expected accept on broken manual path failed card to be rejected")
	}
}

func assertMVPV2CandidateReviewParity(t *testing.T, env *mvpSlice1Env, spec domain.TaskSpec) {
	t.Helper()
	ctx := t.Context()
	cardCand := env.addCard("Task C Candidate Parity", nil, spec)
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardCand.ID, RequestID: env.req.ID, CardID: cardCand.ID}, store.RequestInput{State: "development", ExpectedVersion: cardCand.Version})
	shaC1 := env.commitInCard(cardCand.ID, "shortage_extract.txt", "MODE_REPEAT_V1\n", "cand v1")
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardCand.ID, RequestID: env.req.ID, CardID: cardCand.ID}, store.RequestInput{State: "review", ExpectedVersion: cardCand.Version + 1, Revision: shaC1, Evidence: "C v1"})
	if _, err := env.store.CreateRequestTechOp(ctx, store.RequestTarget{Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardCand.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: cardCand.ID, ExpectedVersion: cardCand.Version + 2, Revision: shaC1,
	}, store.TechOpPolicy{MaxReviewRounds: 5}); err != nil {
		t.Fatal(err)
	}
	env.runWorkersUntil("candidate_review tech-op finished", func() bool {
		ops, lErr := env.store.ListRequestTechOps(ctx, store.RequestTarget{Actor: domain.RequestOwner, RequestID: env.req.ID})
		return lErr == nil && len(ops) == 1 && ops[0].Status == domain.TechOpStatusFailed
	})
	ops, err := env.store.ListRequestTechOps(ctx, store.RequestTarget{Actor: domain.RequestOwner, RequestID: env.req.ID})
	if err != nil || len(ops) != 1 || len(ops[0].Findings) != 1 ||
		ops[0].Findings[0].FindingID != "synth-r1-f1" ||
		!strings.Contains(ops[0].Findings[0].Body, "Mechanism: serial_cardinality_tokenization") ||
		!slices.Equal(ops[0].Findings[0].Sources, []string{"pi-bugs", "agy-adversarial"}) {
		t.Fatalf("candidate_review TechOpFinding lost native FindingID/Body/Sources: ops=%+v err=%v", ops, err)
	}
}

// Observable failure (LM-MVP-REVIEW-02 E2E):
//  1. Through real ACPWorkers + fake revmux, card_review v1 -> v2 under different
//     file/title/source order with 2 intra-round duplicate findings must pass
//     prior criterion/mechanism/effect and sharpened manual_fallback rubric into
//     v2 goal.md, preserve raw gating_count=2 / gate_passed=false while grouping
//     duplicates into 1 CauseGroup, and automatically repeat-stop card A at 2/5
//     (remaining=3) while independent sibling card D passes and is accepted.
//  2. candidate_review through real ACPWorkers + fake revmux preserves native
//     FindingID, Body, and Sources on TechOpFinding.
//  3. Allowed working manual_fallback passes cleanly (non-blocking deferred_debt),
//     whereas an actually broken manual path / false confirmation stays FAILED and
//     is NEVER flipped to PASS by the server.
func TestMVPV2EndToEndCandidateToCardRepeatStopAndManualFallbackDistinction(t *testing.T) {
	callsLog := filepath.Join(t.TempDir(), "revmux-v2-calls.jsonl")
	env := setupMVPSlice1EnvWithRevmux(t, writeMVPV2RevmuxStub(t, callsLog))
	env.callsLog = callsLog

	shortageSpec := domain.TaskSpec{
		Subject:            "Shortage confirmation parser",
		ExpectedResult:     "Only confirmed shortage goes into engineer request; ambiguity stays on manual check.",
		DeliverableKind:    domain.DeliverableKindGit,
		DeliveryTarget:     domain.DeliveryTargetLocal,
		AcceptanceCriteria: "confirmed_shortage_only: only confirmed shortage goes into engineer request; ambiguous rows stay on manual check.",
		VerificationMethod: "go test ./...",
		ManualFallback:     "Route ambiguous serial rows to operator manual check with full raw line and zero auto-request.",
	}
	cardA := env.addCard("Task A Shortage Repeat", nil, shortageSpec)
	assertMVPV2CardARepeatStop(t, env, cardA, callsLog)

	// Independent sibling Card D passes cleanly while Card A is repeat-stopped.
	cardD := env.addCard("Task D Independent Sibling", nil, shortageSpec)
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardD.ID, RequestID: env.req.ID, CardID: cardD.ID}, store.RequestInput{State: "development", ExpectedVersion: cardD.Version})
	shaD := env.commitInCard(cardD.ID, "sibling.txt", "clean sibling\n", "sibling clean")
	env.mustMutate(store.RequestTarget{Action: "move", Actor: cardD.ID, RequestID: env.req.ID, CardID: cardD.ID}, store.RequestInput{State: "review", ExpectedVersion: cardD.Version + 1, Revision: shaD, Evidence: "D ok"})
	env.mustMutate(store.RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardD.ID}, store.RequestInput{
		Revision: shaD, Verification: "verify D",
	})
	env.waitCardReview(cardD.ID, 1, domain.RequestReviewPassed)
	env.mustMutate(store.RequestTarget{Action: "card-run-checks", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardD.ID}, store.RequestInput{Revision: shaD})
	env.waitCardCheckPassed(cardD.ID, shaD)
	env.mustMutate(store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: env.req.ID, CardID: cardD.ID}, store.RequestInput{
		State: "review", ExpectedVersion: cardD.Version + 2, ReviewAction: domain.CardReviewActionAccept, Reason: "D accepted",
	})

	assertMVPV2ManualFallbackPair(t, env, shortageSpec)
	assertMVPV2CandidateReviewParity(t, env, shortageSpec)
}
