package domain

const (
	// EpicChannelMaxTextBytes bounds a single short decision published to an
	// epic channel so cross-request messages stay concise.
	EpicChannelMaxTextBytes = 2048

	EpicChannelModeUnread  = "unread"
	EpicChannelModeHistory = "history"

	EpicChannelAuthorRoleCoordinator = "coordinator"
	EpicChannelAuthorRoleDeveloper   = "developer"
)

// ValidEpicKey reports whether key is a valid explicit, project-scoped epic
// binding key supplied by the owner when creating a request.
func ValidEpicKey(key string) bool {
	if key == "" || len(key) > 128 {
		return false
	}
	for i, r := range key {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		isSep := r == '-' || r == '_' || r == '.'
		if !isAlphaNum && (!isSep || i == 0) {
			return false
		}
	}
	return true
}

// EpicChannelAuthorRole derives the authoritative author role for an assigned
// request participant address (coordinator or developer card UUID).
func EpicChannelAuthorRole(actor string) string {
	if actor == Coordinator {
		return EpicChannelAuthorRoleCoordinator
	}
	return EpicChannelAuthorRoleDeveloper
}

// EpicChannelMessage is an immutable short decision published by an assigned
// participant into the (project_id, epic_key) channel of its own request.
type EpicChannelMessage struct {
	ID              string `json:"id"`
	Seq             int64  `json:"seq"`
	ProjectID       string `json:"project_id"`
	EpicKey         string `json:"epic_key"`
	SourceRequestID string `json:"source_request_id"`
	Author          string `json:"author"`
	AuthorRole      string `json:"author_role"`
	Text            string `json:"text"`
	CreatedAt       string `json:"created_at"`
}

// EpicChannelPage is a read-only paginated slice of an epic channel.
type EpicChannelPage struct {
	ProjectID string               `json:"project_id"`
	EpicKey   string               `json:"epic_key"`
	Mode      string               `json:"mode"`
	ReadSeq   int64                `json:"read_seq"`
	Items     []EpicChannelMessage `json:"items"`
	NextAfter int64                `json:"next_after"`
}

// EpicChannelCursor records the durable, monotonic read position for one
// logical participant (request_id, coordinator or card UUID) across sessions.
type EpicChannelCursor struct {
	RequestID   string `json:"request_id"`
	Participant string `json:"participant"`
	ProjectID   string `json:"project_id"`
	EpicKey     string `json:"epic_key"`
	LastReadSeq int64  `json:"last_read_seq"`
	UpdatedAt   string `json:"updated_at"`
}
