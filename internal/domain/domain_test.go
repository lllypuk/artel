package domain

import "testing"

func TestTransitionTable(t *testing.T) {
	states := []State{Backlog, Queued, InProgress, Done, Cancelled}
	allowed := map[[2]State]bool{
		{Queued, InProgress}: true, {InProgress, Done}: true,
		{InProgress, Backlog}: true, {Backlog, Cancelled}: true,
		{Queued, Cancelled}: true, {InProgress, Cancelled}: true,
		{Done, Backlog}: true, {Cancelled, Backlog}: true,
	}
	for _, from := range states {
		for _, to := range states {
			if got := CanTransition(from, to); got != allowed[[2]State{from, to}] {
				t.Errorf("%s -> %s = %v", from, to, got)
			}
		}
	}
	if CanTransition(State("invalid"), Backlog) {
		t.Fatal("invalid state accepted")
	}
}

func TestCardTransitionMatrix(t *testing.T) {
	stages := []string{"planned", "development", "review", "testing", "pull_request", "release", "done"}
	devAllowed := map[[2]string]bool{
		{"planned", "development"}: true,
		{"development", "review"}:  true,
	}
	coordAllowed := map[[2]string]bool{
		{"review", "testing"}:           true,
		{"review", "development"}:       true,
		{"review", "done"}:              true,
		{"testing", "development"}:      true,
		{"testing", "pull_request"}:     true,
		{"testing", "done"}:             true,
		{"pull_request", "development"}: true,
		{"pull_request", "release"}:     true,
		{"pull_request", "done"}:        true,
		{"release", "development"}:      true,
		{"release", "done"}:             true,
		{"done", "development"}:         true,
	}
	for _, from := range stages {
		for _, to := range stages {
			key := [2]string{from, to}
			if devAllowed[key] && coordAllowed[key] {
				t.Fatalf("role permissions overlap on %s -> %s", from, to)
			}
			if got := CanDeveloperMoveCard(from, to); got != devAllowed[key] {
				t.Errorf("CanDeveloperMoveCard(%s, %s) = %v, want %v", from, to, got, devAllowed[key])
			}
			if got := CanCoordinatorMoveCard(from, to); got != coordAllowed[key] {
				t.Errorf("CanCoordinatorMoveCard(%s, %s) = %v, want %v", from, to, got, coordAllowed[key])
			}
			wantAny := devAllowed[key] || coordAllowed[key]
			if got := CanMoveCard(from, to); got != wantAny {
				t.Errorf("CanMoveCard(%s, %s) = %v, want %v", from, to, got, wantAny)
			}
		}
	}
	for _, invalid := range []string{"", "invalid"} {
		if CanDeveloperMoveCard(invalid, "development") || CanDeveloperMoveCard("planned", invalid) ||
			CanCoordinatorMoveCard(invalid, "done") || CanCoordinatorMoveCard("review", invalid) ||
			CanMoveCard(invalid, "development") || CanMoveCard("review", invalid) {
			t.Fatalf("invalid stage %q accepted", invalid)
		}
	}
}

func TestTextValidation(t *testing.T) {
	for _, value := range []string{"", "  ", string([]byte{0xff})} {
		if ValidateText(value, 1, 120) == nil {
			t.Errorf("accepted %q", value)
		}
	}
	if err := ValidateText("Проект", 1, 6); err != nil {
		t.Fatal(err)
	}
	if ValidateText("1234567", 1, 6) == nil {
		t.Fatal("limit ignored")
	}
}
