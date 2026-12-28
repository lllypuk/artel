package api

import (
	"net/http"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func handleWorkRequestSwitchExecutor(w http.ResponseWriter, r *http.Request, s *store.Store, runtime *app.ACPRuntime) {
	target, _, err := requestIdentity(r, s, "switch-executor")
	if err != nil {
		publicError(w, err)
		return
	}
	if target.Actor != domain.RequestOwner {
		publicError(w, &domain.Error{Code: "forbidden", Message: "operation outside assignment"})
		return
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var in domain.SwitchExecutorInput
	allowed := []string{"profile", "version", "role", "card_id", "expected_block_event_id"}
	required := []string{"profile"}
	fields, ok := decodeResultJSONFields(w, r, &in, allowed, required)
	if !ok {
		return
	}
	for _, pair := range []struct{ key, val string }{
		{"version", in.Version},
		{"role", in.Role},
		{"card_id", in.CardID},
		{"expected_block_event_id", in.ExpectedBlockEventID},
	} {
		if _, present := fields[pair.key]; present && pair.val == "" {
			publicError(w, domain.Invalid(pair.key+" must be non-empty when provided"))
			return
		}
	}
	res, err := s.SwitchRequestExecutor(r.Context(), target, m.Key, in, func() (store.SwitchExecutorResolvedProfile, error) {
		return app.ResolveSwitchExecutorProfile(runtime, in.Profile, in.Version)
	})
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}
