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
	for _, bad := range []string{"", "latest", uuid.NewV4().String(), "room:", "room:bad space", "room:bad\nline"} {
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

	// Unsafe (whitespace/control) and non-idempotent normalizers must be rejected fail-closed.
	unsafeReg, err := domain.NewCallbackClientRegistry(
		domain.CallbackClientSpec{
			Name: "unsafe_ws",
			NormalizeConversationID: func(raw string) (string, bool) {
				return raw, true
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
	for _, bad := range []string{"has space", "has\nnewline", "has\x1besc", strings.Repeat("a", 257)} {
		if _, ok := unsafeReg.NormalizeConversationID("unsafe_ws", bad); ok {
			t.Fatalf("expected universal safety guard to reject %q", bad)
		}
	}
	if _, ok := unsafeReg.NormalizeConversationID("non_idempotent", "abc"); ok {
		t.Fatal("expected non-idempotent normalizer output to be rejected")
	}
}
