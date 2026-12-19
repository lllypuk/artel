//go:build linux

package acp

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// minLandlockABI requires ABI v9 for LANDLOCK_ACCESS_FS_RESOLVE_UNIX
	// (blocking connections to external pathname Unix sockets) in addition to
	// ABI v6 LANDLOCK_SCOPE_SIGNAL and LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET and
	// FS v1-v5 protections (including REFER, TRUNCATE, and IOCTL_DEV).
	minLandlockABI = 9

	landlockReadExecDir   = uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR)
	landlockReadExecFile  = uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE)
	landlockReadOnlyFile  = uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE)
	landlockDevNullFile   = uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE)
	landlockResearchScope = uint64(unix.LANDLOCK_SCOPE_SIGNAL | unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET)

	landlockWriteDir = uint64(
		unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
			unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
			unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
			unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
			unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
			unix.LANDLOCK_ACCESS_FS_MAKE_REG |
			unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
			unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
			unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
			unix.LANDLOCK_ACCESS_FS_MAKE_SYM |
			unix.LANDLOCK_ACCESS_FS_REFER |
			unix.LANDLOCK_ACCESS_FS_TRUNCATE,
	)

	landlockHandledBaseFS = landlockReadExecDir | landlockWriteDir

	seccompGetActionAvail   = 2
	seccompDataOffsetNr     = 0
	seccompDataOffsetArch   = 4
	seccompDataOffsetArg0Lo = 16
	seccompDataOffsetArg0Hi = 20
)

type researchIsolationSpec struct {
	ReadDirs      []string `json:"read_dirs"`
	ReadFiles     []string `json:"read_files"`
	ReadExecFiles []string `json:"read_exec_files"`
	WriteDirs     []string `json:"write_dirs"`
	OptionalRead  []string `json:"optional_read"`
	ForceFail     bool     `json:"force_fail,omitempty"`
}

func probeOSResearchIsolation() error {
	if researchSeccompAuditArch == 0 || len(researchDeniedSyscalls) == 0 {
		return fmt.Errorf("%w: unsupported Linux architecture for seccomp filter", ErrIsolationUnavailable)
	}
	abi, err := queryLandlockABI()
	if err != nil {
		return fmt.Errorf("%w: landlock unavailable (%w)", ErrIsolationUnavailable, err)
	}
	if abi < minLandlockABI {
		return fmt.Errorf("%w: landlock ABI v%d below required v%d", ErrIsolationUnavailable, abi, minLandlockABI)
	}
	if err := probeSeccompFilterSupport(); err != nil {
		return fmt.Errorf("%w: seccomp filter unavailable (%w)", ErrIsolationUnavailable, err)
	}
	return nil
}

func queryLandlockABI() (int, error) {
	r1, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		0,
		0,
		uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION),
	)
	if errno != 0 {
		return 0, errno
	}
	return int(r1), nil
}

func probeSeccompFilterSupport() error {
	action := uint32(unix.SECCOMP_RET_ERRNO)
	_, _, errno := unix.Syscall(
		unix.SYS_SECCOMP,
		uintptr(seccompGetActionAvail),
		0,
		uintptr(unsafe.Pointer(&action)), // #nosec G103 -- Kernel syscall interface requires pointer to uint32 action.
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// applyResearchIsolationOnCurrentThread restricts the caller's already-pinned
// OS thread under NO_NEW_PRIVS, strict Landlock read/write allow-list and
// signal/abstract-socket scoping, and seccomp-BPF metadata-mutation/ABI filter.
// The caller MUST pin the goroutine with runtime.LockOSThread() beforehand and
// never unlock it so the restricted OS thread exits after spawning the adapter.
func applyResearchIsolationOnCurrentThread(spec researchIsolationSpec) error {
	if spec.ForceFail {
		return ErrIsolationUnavailable
	}
	abi, err := queryLandlockABI()
	if err != nil || abi < minLandlockABI {
		return ErrIsolationUnavailable
	}
	if researchSeccompAuditArch == 0 || len(researchDeniedSyscalls) == 0 {
		return ErrIsolationUnavailable
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if err := applyLandlockRuleset(spec); err != nil {
		return err
	}
	return applyResearchSeccompFilter()
}

func applyLandlockRuleset(spec researchIsolationSpec) error {
	handled := landlockHandledBaseFS | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV | unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX
	attr := unix.LandlockRulesetAttr{
		Handled_access_fs: handled,
		Scoped:            landlockResearchScope,
	}
	// Pass the ABI-v6+ prefix size covering Handled_access_fs, Handled_access_net,
	// and Scoped (24 bytes) so kernels on ABI v9..v11+ accept it cleanly.
	attrSize := unsafe.Offsetof(attr.Scoped) + unsafe.Sizeof(attr.Scoped)
	r1, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)), // #nosec G103 -- Kernel syscall interface requires pointer to attr struct.
		attrSize,
		0,
	)
	if errno != 0 {
		return errno
	}
	rulesetFD := int(r1)
	defer func() { _ = unix.Close(rulesetFD) }()

	if err := addLandlockRules(rulesetFD, spec); err != nil {
		return err
	}
	_, _, errno = unix.Syscall(
		unix.SYS_LANDLOCK_RESTRICT_SELF,
		uintptr(rulesetFD),
		0,
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func addLandlockRules(rulesetFD int, spec researchIsolationSpec) error {
	if err := addLandlockPathRule(rulesetFD, "/dev/null", 0, landlockDevNullFile, false); err != nil {
		return err
	}
	for _, dev := range []string{"/dev/zero", "/dev/urandom", "/dev/random"} {
		if err := addLandlockPathRule(rulesetFD, dev, 0, landlockReadOnlyFile, true); err != nil {
			return err
		}
	}
	for _, dir := range spec.WriteDirs {
		if err := addLandlockPathRule(rulesetFD, dir, landlockHandledBaseFS, 0, false); err != nil {
			return err
		}
	}
	for _, dir := range spec.ReadDirs {
		if err := addLandlockPathRule(rulesetFD, dir, landlockReadExecDir, 0, false); err != nil {
			return err
		}
	}
	for _, f := range spec.ReadExecFiles {
		if err := addLandlockPathRule(rulesetFD, f, landlockReadExecDir, landlockReadExecFile, false); err != nil {
			return err
		}
	}
	for _, f := range spec.ReadFiles {
		if err := addLandlockPathRule(rulesetFD, f, landlockReadExecDir, landlockReadOnlyFile, false); err != nil {
			return err
		}
	}
	for _, p := range spec.OptionalRead {
		if err := addLandlockPathRule(rulesetFD, p, landlockReadExecDir, landlockReadExecFile, true); err != nil {
			return err
		}
	}
	return nil
}

func addLandlockPathRule(rulesetFD int, path string, dirAccess, fileAccess uint64, optional bool) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if optional && (errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR)) {
			return nil
		}
		return err
	}
	defer func() { _ = unix.Close(fd) }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	var allowed uint64
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		allowed = dirAccess
	} else {
		allowed = fileAccess
	}
	if allowed == 0 {
		return unix.EINVAL
	}
	rule := unix.LandlockPathBeneathAttr{
		Allowed_access: allowed,
		Parent_fd:      int32(fd), // #nosec G115 -- Valid open file descriptor.
	}
	_, _, errno := unix.Syscall6(
		unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFD),
		uintptr(unix.LANDLOCK_RULE_PATH_BENEATH),
		uintptr(unsafe.Pointer(&rule)), // #nosec G103 -- Kernel syscall interface requires pointer to rule struct.
		0,
		0,
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func applyResearchSeccompFilter() error {
	insns := buildResearchSeccompBPF()
	prog := unix.SockFprog{
		Len:    uint16(len(insns)), // #nosec G115 -- Filter length is fixed and under 64 instructions.
		Filter: &insns[0],
	}
	return unix.Prctl(
		unix.PR_SET_SECCOMP,
		unix.SECCOMP_MODE_FILTER,
		uintptr(unsafe.Pointer(&prog)), // #nosec G103 -- Kernel prctl seccomp filter requires SockFprog pointer.
		0,
		0,
	)
}

func buildResearchSeccompBPF() []unix.SockFilter {
	n := len(researchDeniedSyscalls)
	insns := make([]unix.SockFilter, 0, n+15)
	// Verify architecture to prevent compat-ABI syscall bypass.
	insns = append(insns,
		unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompDataOffsetArch},
		unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, Jf: 0, K: researchSeccompAuditArch},
		unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_KILL_PROCESS},
		unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompDataOffsetNr},
	)
	if researchSeccompX32Bit != 0 {
		// Reject x32 ABI syscalls (nr >= __X32_SYSCALL_BIT) before native nr checks.
		insns = append(insns,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, Jt: 0, Jf: 1, K: researchSeccompX32Bit},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_KILL_PROCESS},
		)
	}
	// Restrict prlimit64 to the calling process itself (args[0] == 0) so the
	// isolated tree cannot inspect or lower the supervisor's resource limits
	// (e.g. RLIMIT_NOFILE) while normal runtime self-queries still work.
	insns = append(insns,
		unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 6, K: unix.SYS_PRLIMIT64},
		unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompDataOffsetArg0Lo},
		unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 3, K: 0},
		unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompDataOffsetArg0Hi},
		unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 1, K: 0},
		unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
		unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EACCES)},
	)
	for i, nr := range researchDeniedSyscalls {
		// Jump past remaining checks + ALLOW to DENY.
		jt := uint8(n - i) // #nosec G115 -- Denied syscall count is small and fixed.
		insns = append(insns, unix.SockFilter{
			Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K,
			Jt:   jt,
			Jf:   0,
			K:    nr,
		})
	}
	insns = append(insns,
		unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
		unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EACCES)},
	)
	return insns
}
