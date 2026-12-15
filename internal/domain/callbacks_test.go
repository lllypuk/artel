package domain_test

import (
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func normalizeRoomAddr(raw string) (string, bool) {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "room:") {
		return "", false
	}
	slug := strings.TrimPrefix(lower, "room:")
	if len(slug) == 0 || len(slug) > 64 {
		return "", false
	}
	for i := range len(slug) {
		c := slug[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return "", false
		}
	}
	return "room:" + slug, true
}

func TestCallbackClientRegistryDefaultsAndCustomRules(t *testing.T) {
	// Visible failure: unconfirmed clients (claude, agy, agterm) accepted in production
	// registry, or Codex accepts non-UUIDs, or a custom client's non-UUID address is
	// rejected / unsafe normalizer output leaks into core state.
	def := domain.DefaultCallbackClientRegistry()
	assertDefaultCallbackRegistry(t, def)
	assertExtendedCallbackRegistry(t, def)
}

func assertDefaultCallbackRegistry(t *testing.T, def *domain.CallbackClientRegistry) {
	t.Helper()
	if got := def.Clients(); !slices.Equal(got, []string{domain.CallbackClientCodex}) {
		t.Fatalf("default production registry clients = %v, want [codex]", got)
	}
	for _, unsupported := range []string{"", "agterm", "claude", "agy", "Codex", "testchat"} {
		if def.Supports(unsupported) || domain.ValidCallbackClient(unsupported) {
			t.Fatalf("default registry must reject %q", unsupported)
		}
	}
	rawUUID := strings.ToUpper(uuid.NewV4().String())
	normUUID, ok := def.NormalizeConversationID(domain.CallbackClientCodex, rawUUID)
	if !ok || normUUID != strings.ToLower(rawUUID) {
		t.Fatalf("codex UUID normalization failed: ok=%v norm=%q", ok, normUUID)
	}
	if !def.IsCanonicalConversationID(domain.CallbackClientCodex, normUUID) || def.IsCanonicalConversationID(domain.CallbackClientCodex, rawUUID) {
		t.Fatalf("codex canonical check failed for %q / %q", normUUID, rawUUID)
	}
	for _, bad := range []string{"", "latest", "active", "00000000-0000-0000-0000-000000000000", "room:alpha-42", normUUID[:12]} {
		if _, ok := def.NormalizeConversationID(domain.CallbackClientCodex, bad); ok {
			t.Fatalf("codex must reject invalid conversation_id %q", bad)
		}
	}
}

func assertExtendedCallbackRegistry(t *testing.T, def *domain.CallbackClientRegistry) {
	t.Helper()
	// Extending default registry does not mutate production defaults.
	ext, err := def.With(domain.CallbackClientSpec{
		Name:                    "testchat",
		NormalizeConversationID: normalizeRoomAddr,
	})
	if err != nil {
		t.Fatalf("With(testchat): %v", err)
	}
	if def.Supports("testchat") {
		t.Fatal("extending default registry must not mutate DefaultCallbackClientRegistry")
	}
	if got := ext.Clients(); !slices.Equal(got, []string{"codex", "testchat"}) {
		t.Fatalf("extended registry clients = %v, want [codex testchat]", got)
	}
	if norm, ok := ext.NormalizeConversationID("testchat", "ROOM:Alpha-42"); !ok || norm != "room:alpha-42" {
		t.Fatalf("testchat normalization failed: ok=%v norm=%q", ok, norm)
	}
	if ext.IsCanonicalConversationID("testchat", "ROOM:Alpha-42") || !ext.IsCanonicalConversationID("testchat", "room:alpha-42") {
		t.Fatal("testchat canonical check mismatch")
	}
	for _, bad := range []string{"", "latest", uuid.NewV4().String(), "room:", "room:bad space", "room:bad\nline", "room:\u212a", " room:alpha-42 "} {
		if _, ok := ext.NormalizeConversationID("testchat", bad); ok {
			t.Fatalf("testchat must reject %q", bad)
		}
	}
	if _, ok := ext.NormalizeConversationID(domain.CallbackClientCodex, "room:alpha-42"); ok {
		t.Fatal("codex must still reject non-UUID in extended registry")
	}
}

func TestCallbackClientRegistryRejectsInvalidSpecsAndUnsafeNormalizers(t *testing.T) {
	if _, err := domain.NewCallbackClientRegistry(domain.CallbackClientSpec{Name: "BadName", NormalizeConversationID: normalizeRoomAddr}); err == nil {
		t.Fatal("expected invalid uppercase client name to fail")
	}
	if _, err := domain.NewCallbackClientRegistry(domain.CallbackClientSpec{Name: "testchat", NormalizeConversationID: nil}); err == nil {
		t.Fatal("expected nil normalizer to fail")
	}
	if _, err := domain.DefaultCallbackClientRegistry().With(domain.CallbackClientSpec{
		Name:                    domain.CallbackClientCodex,
		NormalizeConversationID: domain.NormalizeCodexConversationID,
	}); err == nil {
		t.Fatal("expected duplicate client registration to fail")
	}

	// Unsafe raw inputs (non-ASCII U+212A, whitespace, control, >256 bytes) must be
	// rejected BEFORE calling the client normalizer, even if the normalizer would
	// case-fold, trim, or truncate them into valid ASCII.
	var invoked bool
	unsafeReg, err := domain.NewCallbackClientRegistry(
		domain.CallbackClientSpec{
			Name: "masking_norm",
			NormalizeConversationID: func(raw string) (string, bool) {
				invoked = true
				trimmed := strings.ToLower(strings.TrimSpace(raw))
				if len(trimmed) > 32 {
					trimmed = trimmed[:32]
				}
				return trimmed, true
			},
		},
		domain.CallbackClientSpec{
			Name: "unsafe_result",
			NormalizeConversationID: func(string) (string, bool) {
				return "bad space", true
			},
		},
		domain.CallbackClientSpec{
			Name: "non_idempotent",
			NormalizeConversationID: func(raw string) (string, bool) {
				return "p:" + raw, true
			},
		},
	)
	if err != nil {
		t.Fatalf("NewCallbackClientRegistry: %v", err)
	}
	for _, bad := range []string{"room:\u212a", " room:ok ", "has space", "has\nnewline", "has\x1besc", strings.Repeat("a", 257)} {
		invoked = false
		if _, ok := unsafeReg.NormalizeConversationID("masking_norm", bad); ok || invoked {
			t.Fatalf("expected raw safety guard to reject %q before normalizer (ok=%v invoked=%v)", bad, ok, invoked)
		}
	}
	if norm, ok := unsafeReg.NormalizeConversationID("masking_norm", "ROOM:Alpha-42"); !ok || norm != "room:alpha-42" {
		t.Fatalf("expected valid uppercase ASCII to normalize, got ok=%v norm=%q", ok, norm)
	}
	if _, ok := unsafeReg.NormalizeConversationID("unsafe_result", "abc"); ok {
		t.Fatal("expected unsafe normalizer result to be rejected")
	}
	if _, ok := unsafeReg.NormalizeConversationID("non_idempotent", "abc"); ok {
		t.Fatal("expected non-idempotent normalizer output to be rejected")
	}
}
