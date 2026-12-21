package domain

// BackgroundOperationKind identifies one explicitly supported kind of daemon
// background work tracked in the shared background_operations queue.
type BackgroundOperationKind string

const (
	BackgroundOperationEpicResearch BackgroundOperationKind = "epic_research"
)

// ValidBackgroundOperationKind reports whether kind is explicitly supported.
func ValidBackgroundOperationKind(kind BackgroundOperationKind) bool {
	return kind == BackgroundOperationEpicResearch
}

// BackgroundOperationState is the shared lifecycle state of a queued daemon
// background operation used for slot accounting and crash recovery.
type BackgroundOperationState string

const (
	BackgroundOperationQueued     BackgroundOperationState = "queued"
	BackgroundOperationSetup      BackgroundOperationState = "setup"
	BackgroundOperationRunning    BackgroundOperationState = "running"
	BackgroundOperationSucceeded  BackgroundOperationState = "succeeded"
	BackgroundOperationFailed     BackgroundOperationState = "failed"
	BackgroundOperationSuperseded BackgroundOperationState = "superseded"
	BackgroundOperationUnknown    BackgroundOperationState = "unknown"
)

// ValidBackgroundOperationState reports whether state is a valid lifecycle state.
func ValidBackgroundOperationState(state BackgroundOperationState) bool {
	switch state {
	case BackgroundOperationQueued,
		BackgroundOperationSetup,
		BackgroundOperationRunning,
		BackgroundOperationSucceeded,
		BackgroundOperationFailed,
		BackgroundOperationSuperseded,
		BackgroundOperationUnknown:
		return true
	default:
		return false
	}
}

// TerminalBackgroundOperationState reports whether state is a terminal lifecycle state.
func TerminalBackgroundOperationState(state BackgroundOperationState) bool {
	switch state {
	case BackgroundOperationSucceeded,
		BackgroundOperationFailed,
		BackgroundOperationSuperseded,
		BackgroundOperationUnknown:
		return true
	default:
		return false
	}
}
