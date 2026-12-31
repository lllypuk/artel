package api

import (
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// Wire DTOs preserve the OpenAPI contract independently of storage layouts.
type snapshotDTO struct {
	InstanceID string           `json:"instance_id"`
	EventSeq   int64            `json:"event_seq"`
	Projects   []domain.Project `json:"projects"`
}

func wireSnapshot(s store.Snapshot) snapshotDTO {
	projects := make([]domain.Project, len(s.Projects))
	for i, p := range s.Projects {
		p.ReviewMode = p.EffectiveReviewMode()
		projects[i] = p
	}
	return snapshotDTO{InstanceID: s.InstanceID, EventSeq: s.EventSeq, Projects: projects}
}
