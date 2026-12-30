package io

import (
	"syscall"

	"github.com/pompon0/pompon0-qwen/io/internal/fd"
)

type socket struct {
	file fd.File
}

func (s socket) Close() error {
	return s.file.Close()
}

func (s socket) SyscallConn() (syscall.RawConn, error) {
	return s.file.SyscallConn()
}
