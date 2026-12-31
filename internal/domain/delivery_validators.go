package domain

import (
	"strings"
	"unicode/utf8"
)

// ValidDeliveryGoalID reports whether id is a safe canonical delivery goal
// identifier (lowercase alphanumeric with non-leading '-', '_', or '.').
func ValidDeliveryGoalID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i, r := range id {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		isSep := r == '-' || r == '_' || r == '.'
		if !isAlphaNum && (!isSep || i == 0) {
			return false
		}
	}
	return true
}

// ValidDeliveryBranchName validates a safe local Git branch name (without
// refs/heads/ prefix) for target or delivery branches.
func ValidDeliveryBranchName(name string) bool {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) || strings.TrimSpace(name) != name {
		return false
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") || name == "@" {
		return false
	}
	for seg := range strings.SplitSeq(name, "/") {
		if !validDeliveryBranchSegment(seg) {
			return false
		}
	}
	return validDeliveryBranchChars(name)
}

func validDeliveryBranchSegment(seg string) bool {
	return seg != "" && !strings.HasPrefix(seg, ".") && !strings.HasSuffix(seg, ".") && !strings.HasSuffix(seg, ".lock")
}

func validDeliveryBranchChars(name string) bool {
	for _, r := range name {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	return true
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// ValidDeliveryCheckName reports whether name is a safe identifier for a
// configured trusted verifier profile.
func ValidDeliveryCheckName(name string) bool {
	if len(name) == 0 || len(name) > 64 || !utf8.ValidString(name) || strings.Contains(name, "..") {
		return false
	}
	if !isASCIIAlphaNum(name[0]) {
		return false
	}
	for i := range len(name) {
		b := name[i]
		if !isASCIIAlphaNum(b) && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}
