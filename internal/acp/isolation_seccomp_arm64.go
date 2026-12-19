//go:build linux && arm64

package acp

import "golang.org/x/sys/unix"

const (
	researchSeccompAuditArch = unix.AUDIT_ARCH_AARCH64
	researchSeccompX32Bit    = uint32(0)
)

// researchDeniedSyscalls blocks POSIX metadata mutations that Landlock does not
// mediate (chmod/chown/utimes/xattr) plus escape/bypass primitives (io_uring,
// ptrace, process_vm_*, mount/namespace syscalls).
var researchDeniedSyscalls = []uint32{
	unix.SYS_FCHMOD,
	unix.SYS_FCHMODAT,
	unix.SYS_FCHMODAT2,
	unix.SYS_FCHOWN,
	unix.SYS_FCHOWNAT,
	unix.SYS_UTIMENSAT,
	unix.SYS_SETXATTR,
	unix.SYS_LSETXATTR,
	unix.SYS_FSETXATTR,
	unix.SYS_SETXATTRAT,
	unix.SYS_REMOVEXATTR,
	unix.SYS_LREMOVEXATTR,
	unix.SYS_FREMOVEXATTR,
	unix.SYS_REMOVEXATTRAT,
	unix.SYS_IO_URING_SETUP,
	unix.SYS_PTRACE,
	unix.SYS_PROCESS_VM_READV,
	unix.SYS_PROCESS_VM_WRITEV,
	unix.SYS_MOUNT,
	unix.SYS_UMOUNT2,
	unix.SYS_PIVOT_ROOT,
	unix.SYS_UNSHARE,
	unix.SYS_SETNS,
}
