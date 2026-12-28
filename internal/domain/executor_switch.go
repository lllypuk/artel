package domain

const (
	ProfileOverrideScopeRole        = "role"
	ProfileOverrideScopeParticipant = "participant"

	ExecutorRoleDeveloper   = "developer"
	ExecutorRoleCoordinator = "coordinator"
)

// RequestProfileOverride records a per-request (role-level or card-level) ACP
// profile override applied via switch-executor without modifying project-wide
// bindings or sibling requests.
type RequestProfileOverride struct {
	RequestID      string `json:"request_id"`
	ScopeKind      string `json:"scope_kind"`
	ScopeValue     string `json:"scope_value"`
	ProfileName    string `json:"profile_name"`
	ProfileVersion string `json:"profile_version"`
	AttemptNo      int64  `json:"attempt_no"`
	UpdatedAt      string `json:"updated_at"`
}

// SwitchExecutorInput carries the owner's request to switch the ACP profile
// for a role or specific card inside an active Request.
type SwitchExecutorInput struct {
	Role                 string `json:"role,omitempty"`
	CardID               string `json:"card_id,omitempty"`
	Profile              string `json:"profile"`
	Version              string `json:"version,omitempty"`
	ExpectedBlockEventID string `json:"expected_block_event_id,omitempty"`
}

// SwitchExecutorResult is returned by POST /acp/v1/requests/{request}/switch-executor.
type SwitchExecutorResult struct {
	ID                    string                 `json:"id"`
	Override              RequestProfileOverride `json:"override"`
	UnblockedParticipants []string               `json:"unblocked_participants"`
	ResetParticipants     []string               `json:"reset_participants"`
}
