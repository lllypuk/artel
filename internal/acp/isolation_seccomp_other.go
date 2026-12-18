//go:build linux && !amd64 && !arm64

package acp

const researchSeccompAuditArch = 0

var researchDeniedSyscalls []uint32
