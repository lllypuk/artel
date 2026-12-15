package callbacks

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

// AdapterConfig provides explicitly typed, non-executable local connection
// parameters from CLI or caller options to a registered adapter factory.
// It intentionally never accepts arbitrary executable commands, shell strings,
// permission overrides, or credential paths.
type AdapterConfig struct {
	CodexSocket string
	Timeout     time.Duration
}

// AdapterRegistration binds one domain CallbackClientSpec (client identifier
// and external conversation address validation/normalization rules) to its
// typed adapter factory.
type AdapterRegistration struct {
	Spec  domain.CallbackClientSpec
	Build func(cfg AdapterConfig) (Adapter, error)
}

// Registry is an immutable registry of supported initiator callback clients,
// sharing one canonical client and conversation-address contract with the
// domain, store, API, receiver, recovery, and CLI layers.
type Registry struct {
	clients *domain.CallbackClientRegistry
	entries map[string]AdapterRegistration
}

// NewRegistry validates and constructs an immutable callback adapter registry.
func NewRegistry(regs ...AdapterRegistration) (*Registry, error) {
	specs := make([]domain.CallbackClientSpec, 0, len(regs))
	entries := make(map[string]AdapterRegistration, len(regs))
	for _, reg := range regs {
		if reg.Build == nil {
			return nil, errors.New("callback adapter builder required")
		}
		specs = append(specs, reg.Spec)
		entries[reg.Spec.Name] = reg
	}
	clients, err := domain.NewCallbackClientRegistry(specs...)
	if err != nil {
		return nil, err
	}
	return &Registry{
		clients: clients,
		entries: entries,
	}, nil
}

func validateCodexSocketPath(socket string) error {
	if strings.TrimSpace(socket) == "" {
		return errors.New("--codex-socket required for codex adapter")
	}
	if strings.ContainsRune(socket, 0) {
		return errors.New("invalid --codex-socket path")
	}
	for i := range len(socket) {
		if socket[i] < 0x20 || socket[i] == 0x7f {
			return errors.New("invalid --codex-socket path")
		}
	}
	return local.CheckNoSymlinks(socket)
}

func buildCodexAdapter(cfg AdapterConfig) (Adapter, error) {
	if err := validateCodexSocketPath(cfg.CodexSocket); err != nil {
		return nil, err
	}
	return CodexAppServerAdapter{
		Socket:  cfg.CodexSocket,
		Timeout: cfg.Timeout,
	}, nil
}

// newRegistryForClients binds adapter builders onto an existing domain
// CallbackClientRegistry, enforcing strict bidirectional completeness: every
// client in clients must have a non-nil builder and no extra builder may be
// registered outside clients. The resulting Registry shares the exact same
// *domain.CallbackClientRegistry instance without rebuilding a second copy.
func newRegistryForClients(clients *domain.CallbackClientRegistry, builders map[string]func(AdapterConfig) (Adapter, error)) (*Registry, error) {
	if clients == nil {
		return nil, errors.New("callback client registry required")
	}
	names := clients.Clients()
	entries := make(map[string]AdapterRegistration, len(names))
	for _, name := range names {
		spec, ok := clients.Lookup(name)
		if !ok {
			return nil, fmt.Errorf("missing callback client spec for %q", name)
		}
		build := builders[name]
		if build == nil {
			return nil, fmt.Errorf("missing callback adapter builder for registered client %q", name)
		}
		entries[name] = AdapterRegistration{Spec: spec, Build: build}
	}
	for name := range builders {
		if !clients.Supports(name) {
			return nil, fmt.Errorf("callback adapter builder registered for unknown client %q", name)
		}
	}
	return &Registry{
		clients: clients,
		entries: entries,
	}, nil
}

func defaultAdapterBuilders() map[string]func(AdapterConfig) (Adapter, error) {
	return map[string]func(AdapterConfig) (Adapter, error){
		domain.CallbackClientCodex: buildCodexAdapter,
	}
}

var defaultRegistry = mustNewDefaultRegistry()

func mustNewDefaultRegistry() *Registry {
	reg, err := newRegistryForClients(domain.DefaultCallbackClientRegistry(), defaultAdapterBuilders())
	if err != nil {
		panic(err)
	}
	return reg
}

// DefaultRegistry returns the immutable production callback adapter registry
// (currently enabling only "codex").
func DefaultRegistry() *Registry {
	return defaultRegistry
}

func (r *Registry) effective() *Registry {
	if r == nil {
		return defaultRegistry
	}
	return r
}

// With returns a new immutable registry containing all registrations in r plus regs.
func (r *Registry) With(regs ...AdapterRegistration) (*Registry, error) {
	base := r.effective()
	combined := make([]AdapterRegistration, 0, len(base.entries)+len(regs))
	for _, name := range base.clients.Clients() {
		combined = append(combined, base.entries[name])
	}
	combined = append(combined, regs...)
	return NewRegistry(combined...)
}

// Clients returns the underlying domain CallbackClientRegistry so store, API,
// receiver, recovery, and CLI share identical client and address rules.
func (r *Registry) Clients() *domain.CallbackClientRegistry {
	return r.effective().clients
}

// Supports reports whether client is registered in r.
func (r *Registry) Supports(client string) bool {
	return r.effective().clients.Supports(client)
}

// SupportedClients returns a sorted copy of registered client identifiers.
func (r *Registry) SupportedClients() []string {
	return r.effective().clients.Clients()
}

// NormalizeConversationID validates and normalizes raw for client.
func (r *Registry) NormalizeConversationID(client, raw string) (string, bool) {
	return r.effective().clients.NormalizeConversationID(client, raw)
}

// IsCanonicalConversationID reports whether raw is already canonical for client.
func (r *Registry) IsCanonicalConversationID(client, raw string) bool {
	return r.effective().clients.IsCanonicalConversationID(client, raw)
}

// BuildAdapter constructs the registered Adapter for client from validated,
// non-executable local connection options.
func (r *Registry) BuildAdapter(client string, cfg AdapterConfig) (Adapter, error) {
	eff := r.effective()
	reg, ok := eff.entries[client]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedClient, client)
	}
	if client != domain.CallbackClientCodex && cfg.CodexSocket != "" {
		return nil, errors.New("--codex-socket is only valid for --client codex")
	}
	if cfg.Timeout < 0 {
		return nil, errors.New("non-negative adapter timeout required")
	}
	adapter, err := reg.Build(cfg)
	if err != nil {
		return nil, err
	}
	if adapter == nil || adapter.Client() != client {
		return nil, errors.New("callback adapter client mismatch")
	}
	return adapter, nil
}
