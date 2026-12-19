//go:build linux && !amd64 && !arm64

package acp

const (
	researchSeccompAuditArch = 0
	researchSeccompX32Bit    = uint32(0)
)

var researchDeniedSyscalls []uint32
