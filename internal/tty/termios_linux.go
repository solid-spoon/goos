//go:build linux

// Package tty — драйвер терминала и виртуальные консоли GoOS.
// Этот файл: Linux-реализация raw-режима (ioctl TCGETS/TCSETSF).
package tty

import (
	"syscall"
	"unsafe"
)

// rawTermios — минимальная копия struct termios (Linux).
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

// RawSession — сессия raw-режима терминала с восстановлением.
type RawSession struct {
	fd   uintptr
	orig rawTermios
	ok   bool
}

// Linux ioctl-коды termios.
const (
	tcgets  uintptr = 0x5401 // TCGETS
	tcsetsf uintptr = 0x5404 // TCSETSF
)

// Linux termios-флаги.
const (
	tBRKINT = 0x0002
	tICRNL  = 0x0100
	tINPCK  = 0x0010
	tISTRIP = 0x0020
	tIXON   = 0x0400
	tOPOST  = 0x0001
	tCS8    = 0x0030
	tECHO   = 0x0008
	tICANON = 0x0002
	tIEXTEN = 0x8000
	tISIG   = 0x0001
	tVMIN   = 6
	tVTIME  = 5
)

// enterRawTermios переводит stdin в raw-режим (Linux ioctl).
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
