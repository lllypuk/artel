//go:build linux && amd64

package acp

import "golang.org/x/sys/unix"

const (
	researchSeccompAuditArch = unix.AUDIT_ARCH_X86_64
	// researchSeccompX32Bit is __X32_SYSCALL_BIT on Linux x86_64. Syscall
	// numbers with this bit set invoke the x32 ABI and must be rejected before
	// comparing against native x86_64 syscall numbers.
	researchSeccompX32Bit = uint32(0x40000000)
)

// researchDeniedSyscalls blocks POSIX metadata mutations that Landlock does not
// mediate (chmod/chown/utimes/xattr) plus escape/bypass primitives (io_uring,
// ptrace, process_vm_*, mount/namespace syscalls).
var researchDeniedSyscalls = []uint32{
	unix.SYS_CHMOD,
	unix.SYS_FCHMOD,
	unix.SYS_FCHMODAT,
	unix.SYS_FCHMODAT2,
	unix.SYS_CHOWN,
	unix.SYS_FCHOWN,
	unix.SYS_LCHOWN,
	unix.SYS_FCHOWNAT,
	unix.SYS_UTIME,
	unix.SYS_UTIMES,
	unix.SYS_FUTIMESAT,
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
