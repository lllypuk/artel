package domain

import (
	"strings"
	"testing"
	"uuid"
)

func TestValidateProjectACPBinding(t *testing.T) {
	validDigest := strings.Repeat("a", ProfileVersionHexLen)
	base := ProjectACPBinding{
		ProjectID:             uuid.NewV4().String(),
		Version:               1,
		CanonicalRoot:         "/srv/repos/demo",
		RepoCommonDir:         "/srv/repos/demo/.git",
		ObjectFormat:          "sha1",
		Coordinator:           ProfileRef{Name: "codex-coord.v1", Version: validDigest},
		Developer:             ProfileRef{Name: "agy_dev-1", Version: validDigest},
		Review:                &ProfileRef{Name: "revmux-std", Version: validDigest},
		Research:              &ProfileRef{Name: "research-native", Version: validDigest},
		DeliveryChecks:        &ProfileRef{Name: "go-checks", Version: validDigest},
		MaxConcurrentRequests: 2,
	}
	if err := ValidateProjectACPBinding(base); err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}

	minimal := base
	minimal.ObjectFormat = ""
	minimal.Review = nil
	minimal.Research = nil
	minimal.DeliveryChecks = nil
	minimal.MaxConcurrentRequests = 1
	if err := ValidateProjectACPBinding(minimal); err != nil {
		t.Fatalf("minimal binding rejected: %v", err)
	}

	cases := map[string]func(*ProjectACPBinding){
		"bad_project_id":        func(b *ProjectACPBinding) { b.ProjectID = "not-a-uuid" },
		"zero_version":          func(b *ProjectACPBinding) { b.Version = 0 },
		"relative_root":         func(b *ProjectACPBinding) { b.CanonicalRoot = "repos/demo" },
		"root_slash":            func(b *ProjectACPBinding) { b.CanonicalRoot = "/" },
		"unclean_root":          func(b *ProjectACPBinding) { b.CanonicalRoot = "/srv/repos/../demo" },
		"relative_common_dir":   func(b *ProjectACPBinding) { b.RepoCommonDir = ".git" },
		"bad_object_format":     func(b *ProjectACPBinding) { b.ObjectFormat = "md5" },
		"bad_coord_name_slash":  func(b *ProjectACPBinding) { b.Coordinator.Name = "a/b" },
		"bad_coord_name_dotdot": func(b *ProjectACPBinding) { b.Coordinator.Name = "a..b" },
		"bad_coord_name_dash":   func(b *ProjectACPBinding) { b.Coordinator.Name = "-coord" },
		"bad_coord_name_len":    func(b *ProjectACPBinding) { b.Coordinator.Name = strings.Repeat("a", MaxProfileNameBytes+1) },
		"bad_coord_version_len": func(b *ProjectACPBinding) { b.Coordinator.Version = "abc" },
		"bad_coord_version_up":  func(b *ProjectACPBinding) { b.Coordinator.Version = strings.Repeat("A", ProfileVersionHexLen) },
		"bad_dev_ref":           func(b *ProjectACPBinding) { b.Developer.Name = "" },
		"bad_review_ref":        func(b *ProjectACPBinding) { b.Review = &ProfileRef{Name: "rev", Version: "short"} },
		"bad_research_ref":      func(b *ProjectACPBinding) { b.Research = &ProfileRef{Name: "", Version: validDigest} },
		"bad_checks_ref":        func(b *ProjectACPBinding) { b.DeliveryChecks = &ProfileRef{Name: "chk/1", Version: validDigest} },
		"limit_zero":            func(b *ProjectACPBinding) { b.MaxConcurrentRequests = 0 },
		"limit_too_high":        func(b *ProjectACPBinding) { b.MaxConcurrentRequests = MaxProjectConcurrentRequests + 1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b := base
			mutate(&b)
			if err := ValidateProjectACPBinding(b); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
}
