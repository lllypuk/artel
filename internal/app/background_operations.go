package app

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// ErrUnsupportedBackgroundWork reports that a claimed background operation has
// an unknown or unregistered kind and cannot be dispatched.
var ErrUnsupportedBackgroundWork = errors.New("unsupported background work")

// BackgroundWorkRunner configures background-operation claim flags and executes
// claimed background operations for ACPWorkers project slots outside SQLite.
type BackgroundWorkRunner interface {
	ApplyClaimOptions(opts *store.ProjectWorkClaimOptions)
	Run(ctx context.Context, project acp.Project, work *store.ClaimedProjectWork, lock *os.File, workspaces *RequestWorkspaces) error
}

// BackgroundOperationOption registers a concrete handler on BackgroundOperations.
type BackgroundOperationOption func(*BackgroundOperations)

// BackgroundOperations dispatches claimed background operations to explicitly
// registered kind-specific handlers while keeping unsupported kinds disabled.
type BackgroundOperations struct {
	research *EpicResearchQueueHandler
}

// NewBackgroundOperations creates a background operation dispatcher with only
// the explicitly supplied handlers enabled.
func NewBackgroundOperations(opts ...BackgroundOperationOption) *BackgroundOperations {
	b := &BackgroundOperations{}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// WithEpicResearch enables the isolated epic research queue handler.
func WithEpicResearch(handler *EpicResearchQueueHandler) BackgroundOperationOption {
	return func(b *BackgroundOperations) {
		b.research = handler
	}
}

// ApplyClaimOptions applies background-operation enablement flags from the
// registered handlers onto opts without altering core concurrency limits,
// review caps, or profile resolvers.
func (b *BackgroundOperations) ApplyClaimOptions(opts *store.ProjectWorkClaimOptions) {
	if b == nil || opts == nil {
		return
	}
	opts.IncludeResearch = b.research != nil
}

// Run executes one claimed background operation via its registered handler,
// returning ErrUnsupportedBackgroundWork for unknown or unregistered kinds.
func (b *BackgroundOperations) Run(
	ctx context.Context,
	project acp.Project,
	work *store.ClaimedProjectWork,
	lock *os.File,
	workspaces *RequestWorkspaces,
) error {
	if b == nil || work == nil {
		return fmt.Errorf("%w: missing background work or runner", ErrUnsupportedBackgroundWork)
	}
	switch kind := work.BackgroundKind(); kind {
	case domain.BackgroundOperationEpicResearch:
		if b.research == nil {
			return fmt.Errorf("%w: %s handler not registered", ErrUnsupportedBackgroundWork, kind)
		}
		return b.research.Run(ctx, project, work.Research, lock, workspaces)
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedBackgroundWork, kind)
	}
}
