package app

import (
	"context"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func (w *ACPWorkers) ExecuteClaimedAcceptanceCheckForTest(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	claimed *store.ClaimedAcceptanceCheck,
	rawCfg *acp.DeliveryChecksConfig,
) error {
	return w.runAcceptanceCheck(ctx, snap, claimed, rawCfg, nil)
}

// ExportArtifactSnapshotForTest invokes the exact production artifact input
// snapshot helper for black-box isolation tests in package app_test.
func ExportArtifactSnapshotForTest(ctx context.Context, s *store.Store, dataDir, requestID, cardID string) (string, func(), error) {
	w := &ACPWorkers{Database: s, Paths: local.Paths{DataDir: dataDir}}
	val, err := s.ReadRequest(ctx, store.RequestTarget{
		Action: "card", Actor: domain.RequestOwner, RequestID: requestID, CardID: cardID,
	}, store.RequestQuery{})
	if err != nil {
		return "", nil, err
	}
	card := val.(domain.RequestCard)
	verified, cleanup, err := w.prepareArtifactCardWorkspaceInGitProject(ctx, &store.ACPAssignment{RequestID: requestID, Participant: cardID}, card, nil)
	if err != nil {
		return "", nil, err
	}
	return verified.Binding.WorktreePath, cleanup, nil
}

// PrepareNonGitArtifactWorkspaceForTest invokes the real worker non-Git
// workspace dispatcher (for both coordinator and developer roles) for black-box
// isolation tests.
func PrepareNonGitArtifactWorkspaceForTest(ctx context.Context, s *store.Store, dataDir, workspace, profHome, requestID, participant string) (string, func(), error) {
	w := &ACPWorkers{Database: s, Paths: local.Paths{DataDir: dataDir}}
	verified, cleanup, reason, _, err := w.prepareVerifiedNonGitTurnWorkspace(ctx, &store.ACPAssignment{
		RequestID:       requestID,
		Participant:     participant,
		Workspace:       workspace,
		ProtocolVersion: domain.RequestProtocolTaskResult,
	}, acp.Profile{Home: profHome})
	if err != nil {
		return "", nil, err
	}
	if reason != "" {
		return "", nil, domain.Conflict(reason)
	}
	return verified.Binding.WorktreePath, cleanup, nil
}

// PrepareTaskResultOrRequestWorkspaceForTest invokes the real Git workspace
// dispatcher for task_result_v1 cards (testing planned unready/consulted turns).
func PrepareTaskResultOrRequestWorkspaceForTest(ctx context.Context, s *store.Store, ws *RequestWorkspaces, dataDir, workspace, requestID, participant string) (string, func(), error) {
	w := &ACPWorkers{Database: s, Paths: local.Paths{DataDir: dataDir}}
	verified, cleanup, err := w.prepareTaskResultOrRequestWorkspace(ctx, &store.ACPAssignment{
		RequestID:       requestID,
		Participant:     participant,
		Workspace:       workspace,
		ProtocolVersion: domain.RequestProtocolTaskResult,
	}, ws)
	if err != nil {
		return "", nil, err
	}
	return verified.Binding.WorktreePath, cleanup, nil
}
