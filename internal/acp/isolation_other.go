//go:build !linux

package acp

import "fmt"

type researchIsolationSpec struct {
	ReadDirs      []string `json:"read_dirs"`
	ReadFiles     []string `json:"read_files"`
	ReadExecFiles []string `json:"read_exec_files"`
	WriteDirs     []string `json:"write_dirs"`
	OptionalRead  []string `json:"optional_read"`
	ForceFail     bool     `json:"force_fail,omitempty"`
}

func probeOSResearchIsolation() error {
	return fmt.Errorf("%w: OS read-only research isolation requires Linux with Landlock and seccomp", ErrIsolationUnavailable)
}

func applyResearchIsolationOnCurrentThread(researchIsolationSpec) error {
	return ErrIsolationUnavailable
}
