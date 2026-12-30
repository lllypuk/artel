package domain

import (
	"path/filepath"
	"strings"
	"uuid"
)

const (
	// MaxProfileNameBytes bounds owner-chosen named profile identifiers.
	MaxProfileNameBytes = 64
	// ProfileVersionHexLen is the exact SHA-256 hex digest length for profile versions.
	ProfileVersionHexLen = 64
	// MaxProjectConcurrentRequests matches the per-project ACP concurrency cap.
	MaxProjectConcurrentRequests = 8
)

// ProfileRef pins one trusted named profile in the daemon's private catalog by
// name and canonical SHA-256 content version digest. It never holds commands,
// filesystem paths, or secrets.
type ProfileRef struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ProjectACPBinding records one project's durable link to trusted named
// profiles and verified repository identity in SQLite. Commands, executable
// paths, private HOMEs, and secrets stay in the owner's private ACP config.
type ProjectACPBinding struct {
	ProjectID             string      `json:"project_id"`
	Version               int64       `json:"version"`
	CanonicalRoot         string      `json:"canonical_root"`
	RepoCommonDir         string      `json:"repo_common_dir"`
	ObjectFormat          string      `json:"object_format,omitempty"`
	Coordinator           ProfileRef  `json:"coordinator,omitzero"`
	Developer             ProfileRef  `json:"developer"`
	Review                *ProfileRef `json:"review,omitempty"`
	Research              *ProfileRef `json:"research,omitempty"`
	DeliveryChecks        *ProfileRef `json:"delivery_checks,omitempty"`
	MaxConcurrentRequests int         `json:"max_concurrent_requests"`
	CreatedAt             string      `json:"created_at"`
	UpdatedAt             string      `json:"updated_at"`
}

// ProjectAttachmentReceipt is the durable JSON receipt returned when an owner
// attaches a project and its trusted ACP profile binding without restarting arteld.
// It never exposes profile commands, executable paths, private HOMEs, or secrets.
type ProjectAttachmentReceipt struct {
	Project        Project           `json:"project"`
	Binding        ProjectACPBinding `json:"binding"`
	HeadRevision   string            `json:"head_revision"`
	CreatedProject bool              `json:"created_project"`
}

// ProjectBindingUpdateReceipt is the durable JSON receipt returned when an owner
// atomically updates a project's durable ACP profile binding (and optionally
// its review_mode) live without restarting arteld.
type ProjectBindingUpdateReceipt struct {
	Project      Project           `json:"project"`
	Binding      ProjectACPBinding `json:"binding"`
	HeadRevision string            `json:"head_revision"`
}

// ValidProfileName reports whether name is a safe owner-chosen catalog
// identifier (ASCII alnum start, only [a-zA-Z0-9._-], no "..", 1..64 bytes).
func ValidProfileName(name string) bool {
	if len(name) == 0 || len(name) > MaxProfileNameBytes || strings.Contains(name, "..") {
		return false
	}
	if !isProfileASCIIAlphaNum(name[0]) {
		return false
	}
	for i := range len(name) {
		b := name[i]
		if !isProfileASCIIAlphaNum(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func isProfileASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// ValidProfileVersion reports whether version is a 64-character lowercase hex
// SHA-256 digest.
func ValidProfileVersion(version string) bool {
	if len(version) != ProfileVersionHexLen {
		return false
	}
	for i := range len(version) {
		b := version[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

// ValidProfileRef reports whether ref has a valid profile name and version digest.
func ValidProfileRef(ref ProfileRef) bool {
	return ValidProfileName(ref.Name) && ValidProfileVersion(ref.Version)
}

// ValidOptionalProfileRef reports whether ref is nil or a valid ProfileRef.
func ValidOptionalProfileRef(ref *ProfileRef) bool {
	return ref == nil || ValidProfileRef(*ref)
}

// ValidProjectObjectFormat reports whether format is empty, "sha1", or "sha256".
func ValidProjectObjectFormat(format string) bool {
	return format == "" || format == "sha1" || format == "sha256"
}

func cleanAbsoluteNonRoot(path string) bool {
	return path != "" && path != "/" && filepath.IsAbs(path) && filepath.Clean(path) == path
}

// ValidateProjectACPBinding validates all structural invariants of a durable
// project ACP binding without consulting disk or network state.
func ValidateProjectACPBinding(b ProjectACPBinding) error {
	parsed, err := uuid.Parse(b.ProjectID)
	if err != nil || parsed.String() != b.ProjectID {
		return Invalid("invalid project identifier")
	}
	if b.Version < 1 {
		return Invalid("binding version must be positive")
	}
	if !cleanAbsoluteNonRoot(b.CanonicalRoot) {
		return Invalid("canonical root must be a clean absolute path")
	}
	if !cleanAbsoluteNonRoot(b.RepoCommonDir) {
		return Invalid("repository common dir must be a clean absolute path")
	}
	if !ValidProjectObjectFormat(b.ObjectFormat) {
		return Invalid("unsupported git object format")
	}
	if (b.Coordinator.Name != "" || b.Coordinator.Version != "") && !ValidProfileRef(b.Coordinator) {
		return Invalid("invalid coordinator profile reference")
	}
	if !ValidProfileRef(b.Developer) {
		return Invalid("invalid developer profile reference")
	}
	if !ValidOptionalProfileRef(b.Review) {
		return Invalid("invalid review profile reference")
	}
	if !ValidOptionalProfileRef(b.Research) {
		return Invalid("invalid research profile reference")
	}
	if !ValidOptionalProfileRef(b.DeliveryChecks) {
		return Invalid("invalid delivery check profile reference")
	}
	if b.MaxConcurrentRequests < 1 || b.MaxConcurrentRequests > MaxProjectConcurrentRequests {
		return Invalid("max_concurrent_requests must be between 1 and 8")
	}
	return nil
}

// HasCoordinator reports whether the binding configures a coordinator profile
// (false for direct-only single-developer project bindings).
func (b ProjectACPBinding) HasCoordinator() bool {
	return b.Coordinator.Name != "" && b.Coordinator.Version != ""
}
