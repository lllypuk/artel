package app

import (
	"context"

	"github.com/lllypuk/artel/internal/acp"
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
