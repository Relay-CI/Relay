//go:build linux && arm64

package main

const (
	seccompAuditArch = 0xc00000b7 // AUDIT_ARCH_AARCH64
	seccompX32Bit    = 0
)

func seccompDenied() []uintptr { return seccompCommonDenied() }
