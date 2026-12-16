//go:build darwin || freebsd || openbsd || netbsd

// Package tty provides terminal handling and GoOS virtual consoles.
// This file implements raw mode on BSD/macOS using ioctl TIOCGETA/TIOCSETAF.
package tty

import (
	"syscall"
	"unsafe"
)

// rawTermios is the minimal BSD termios structure required here.
type rawTermios struct {
	Iflag  uint32
	Oflag  uint32
	Cflag  uint32
	Lflag  uint32
	Line   byte
	Cc     [32]byte
	Ispeed uint32
	Ospeed uint32
}

// RawSession represents a terminal raw-mode session that can be restored.
type RawSession struct {
	fd   uintptr
	orig rawTermios
	ok   bool
}

// BSD-family termios ioctl request codes (macOS, FreeBSD, OpenBSD, and NetBSD).
const (
	tcgets  uintptr = 0x40487413 // TIOCGETA
	tcsetsf uintptr = 0x80487416 // TIOCSETAF
)

// BSD termios flags.
const (
	tBRKINT = 0x00000002
	tICRNL  = 0x00000100
	tINPCK  = 0x00000010
	tISTRIP = 0x00000020
	tIXON   = 0x00000200
	tOPOST  = 0x00000001
	tCS8    = 0x00000300
	tECHO   = 0x00000008
	tICANON = 0x00000100
	tIEXTEN = 0x00000400
	tISIG   = 0x00000080
	tVMIN   = 16 // VMIN
	tVTIME  = 17 // VTIME
)

// enterRawTermios switches stdin to raw mode using BSD ioctl.
func enterRawTermios(fd uintptr) (*RawSession, error) {
	rs := &RawSession{fd: fd}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, tcgets, uintptr(unsafe.Pointer(&rs.orig))); errno != 0 {
		return rs, errno
	}
	raw := rs.orig
	raw.Iflag &^= tBRKINT | tICRNL | tINPCK | tISTRIP | tIXON
	raw.Oflag &^= tOPOST
	raw.Cflag |= tCS8
	raw.Lflag &^= tECHO | tICANON | tIEXTEN | tISIG
	raw.Cc[tVMIN] = 1
	raw.Cc[tVTIME] = 0

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, tcsetsf, uintptr(unsafe.Pointer(&raw))); errno != 0 {
		return rs, errno
	}
	rs.ok = true
	return rs, nil
}

func (rs *RawSession) restoreTermios() {
	if rs != nil && rs.ok {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, rs.fd, tcsetsf, uintptr(unsafe.Pointer(&rs.orig)))
		rs.ok = false
	}
}
