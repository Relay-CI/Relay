//go:build linux && amd64

package main

import "golang.org/x/sys/unix"

const (
	seccompAuditArch = 0xc000003e // AUDIT_ARCH_X86_64
	seccompX32Bit    = 0x40000000 // __X32_SYSCALL_BIT: refuse the x32 ABI entirely
)

func seccompDenied() []uintptr {
	return append(seccompCommonDenied(),
		unix.SYS_IOPL, unix.SYS_IOPERM, unix.SYS_CREATE_MODULE, unix.SYS_GET_KERNEL_SYMS,
		unix.SYS_QUERY_MODULE, unix.SYS_USELIB, unix.SYS_USTAT, unix.SYS_SYSFS,
		unix.SYS__SYSCTL, unix.SYS_VHANGUP,
	)
}
