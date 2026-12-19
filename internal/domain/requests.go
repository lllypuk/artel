package domain

// Request participants have stable addresses within a request. Each developer
// address is the UUID of its assigned card, including across review returns.
const (
	RequestOwner = "owner"
	Coordinator  = "coordinator"

	CardConsultationPending  = "pending"
	CardConsultationResolved = "resolved"

	RequestClosedExternal = "closed_external"
)

// IsRequestClosed reports whether the request has reached a terminal state.
func IsRequestClosed(state string) bool {
	return state == "done" || state == RequestClosedExternal
}

type ExternalRequestClosure struct {
	RequestID    string `json:"request_id"`
	Reason       string `json:"reason"`
	ClosedAt     string `json:"closed_at"`
	Revision     string `json:"revision"`
	BlockEventID string `json:"block_event_id"`
}

type RequestWorkspace struct {
	BaseRevision string `json:"base_revision"`
	Branch       string `json:"branch"`
	Path         string `json:"path"`
	State        string `json:"state"`
}

type RequestOutcome struct {
	Workspace *RequestWorkspace `json:"workspace"`
	Result    *RequestResult    `json:"result"`
}

type Request struct {
	EpicWork        *EpicWork               `json:"epic_work,omitempty"`
	ID              string                  `json:"id"`
	ProjectID       string                  `json:"project_id"`
	Goal            string                  `json:"goal"`
	DeliveryGoalID  string                  `json:"delivery_goal_id,omitempty"`
	EpicKey         string                  `json:"epic_key,omitempty"`
	State           string                  `json:"state"`
	Coordinator     string                  `json:"coordinator"`
	ReviewRequired  bool                    `json:"review_required"`
	Workspace       *RequestWorkspace       `json:"workspace"`
	Result          *RequestResult          `json:"result"`
	ExternalClosure *ExternalRequestClosure `json:"external_closure,omitempty"`
	CreatedAt       string                  `json:"created_at"`
}

type VerifiedCard struct {
	CardID   string `json:"card_id"`
	Version  int64  `json:"version"`
	Revision string `json:"revision"`
}

type RequestResult struct {
	EpicGoalVersion int64          `json:"epic_goal_version,omitempty"`
	Cards           []VerifiedCard `json:"cards"`
	Revision        string         `json:"revision"`
	Verification    string         `json:"verification"`
	Summary         string         `json:"summary,omitempty"`
	Author          string         `json:"author"`
	CreatedAt       string         `json:"created_at"`
}

type RequestCard struct {
	ID           string   `json:"id"`
	RequestID    string   `json:"request_id"`
	Title        string   `json:"title"`
	Developer    string   `json:"developer"`
	DependsOn    []string `json:"depends_on"`
	State        string   `json:"state"`
	Consultation string   `json:"consultation,omitempty"`
	Revision     string   `json:"revision"`
	Version      int64    `json:"version"`
}

// InConsultation reports whether the card is held in planned state for
// pre-implementation developer consultation until the coordinator approves it.
func (c RequestCard) InConsultation() bool {
	return c.Consultation == CardConsultationPending
}

type CardTransition struct {
	RequestID string `json:"request_id"`
	CardID    string `json:"card_id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Revision  string `json:"revision"`
	Version   int64  `json:"version"`
	Author    string `json:"author"`
	Reason    string `json:"reason"`
	CreatedAt string `json:"created_at"`
}

type ChannelMessage struct {
	ID        string `json:"id"`
	RequestID string `json:"request_id"`
	Author    string `json:"author"`
	Recipient string `json:"recipient"`
	Text      string `json:"text"`
	CreatedAt string `json:"created_at"`
}

type RequestDecision struct {
	ID             string   `json:"id"`
	RequestID      string   `json:"request_id"`
	Author         string   `json:"author"`
	Recipient      string   `json:"recipient"`
	Question       string   `json:"question"`
	Options        []string `json:"options"`
	Recommendation string   `json:"recommendation"`
	Scope          string   `json:"scope"`
	Choice         string   `json:"choice"`
	AnsweredBy     string   `json:"answered_by"`
	AnsweredAt     string   `json:"answered_at"`
	CreatedAt      string   `json:"created_at"`
}

func CardStage(s string) bool {
	switch s {
	case "planned", "development", "review", "testing", "pull_request", "release", "done":
		return true
	}
	return false
}

// CanDeveloperMoveCard reports whether the card's responsible developer may
// transition between from and to. Developers can only start planned work and
// submit a committed revision to review.
func CanDeveloperMoveCard(from, to string) bool {
	return (from == "planned" && to == "development") || (from == "development" && to == "review")
}

// CanCoordinatorMoveCard reports whether the request coordinator may advance a
// submitted card or return it to development. A local-only delivery can finish
// after review or testing; projects with a remote delivery boundary can
// continue through pull request and release. Returns to development are also
// allowed from done while the request remains open.
func CanCoordinatorMoveCard(from, to string) bool {
	switch from {
	case "review":
		return to == "testing" || to == "development" || to == "done"
	case "testing":
		return to == "development" || to == "pull_request" || to == "done"
	case "pull_request":
		return to == "development" || to == "release" || to == "done"
	case "release":
		return to == "development" || to == "done"
	case "done":
		return to == "development"
	default:
		return false
	}
}

// CanMoveCard reports whether any role can move a card from from to to.
func CanMoveCard(from, to string) bool {
	return CanDeveloperMoveCard(from, to) || CanCoordinatorMoveCard(from, to)
}
