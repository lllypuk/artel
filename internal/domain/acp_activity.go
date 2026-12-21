package domain

// ACPActivity contains the only adapter-supplied values retained as activity.
type ACPActivity struct {
	Kind   string
	Status string
}

func (a ACPActivity) Valid() bool {
	if !a.ValidKind() {
		return false
	}
	switch a.Status {
	case "pending", "in_progress", "completed", "failed":
		return true
	default:
		return false
	}
}

func (a ACPActivity) ValidKind() bool {
	switch a.Kind {
	case "read", "edit", "delete", "move", "search", "execute", "fetch":
		return true
	default:
		return false
	}
}
