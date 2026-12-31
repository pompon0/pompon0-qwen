package io

import (
	"encoding/binary"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// MaxMessageFiles is Linux's SCM_MAX_FD limit for one SCM_RIGHTS message.
const MaxMessageFiles = 253

// UnixControl carries file descriptors in a Unix socket message.
type UnixControl struct {
	Files []*os.File
}

func (control UnixControl) encode() ([]byte, error) {
	if len(control.Files) > MaxMessageFiles {
		return nil, fmt.Errorf("socket message has %d files, maximum is %d", len(control.Files), MaxMessageFiles)
	}
	if len(control.Files) == 0 {
		return nil, nil
	}
	descriptors := make([]int, len(control.Files))
	for i, file := range control.Files {
		raw, err := file.SyscallConn()
		if err != nil {
			return nil, fmt.Errorf("SyscallConn(message file %d): %w", i, err)
		}
		if err := raw.Control(func(fd uintptr) { descriptors[i] = int(fd) }); err != nil {
			return nil, fmt.Errorf("Control(message file %d): %w", i, err)
		}
	}
	return unix.UnixRights(descriptors...), nil
}

func decodeUnixControl(data []byte, maxFiles, flags int) (_ UnixControl, err error) {
	var control UnixControl
	defer func() {
		if err != nil {
			for _, file := range control.Files {
				_ = file.Close()
			}
		}
	}()
	for len(data) != 0 {
		if len(data) < unix.CmsgLen(0) {
			return UnixControl{}, fmt.Errorf("incomplete Unix control header: %w", unix.EINVAL)
		}
		header, body, rest, err := unix.ParseOneSocketControlMessage(data)
		if err != nil {
			return UnixControl{}, fmt.Errorf("ParseOneSocketControlMessage(): %w", err)
		}
		data = rest
		if header.Level != unix.SOL_SOCKET {
			continue
		}
		switch header.Type {
		case unix.SCM_RIGHTS:
			for len(body) >= 4 {
				descriptor := binary.NativeEndian.Uint32(body)
				control.Files = append(control.Files, os.NewFile(uintptr(descriptor), "Unix message file"))
				body = body[4:]
			}
		case unix.SCM_PIDFD:
			// A socket imported with SO_PASSPIDFD can receive a PID descriptor.
			// UnixControl only exposes descriptors passed with SCM_RIGHTS.
			if len(body) >= 4 {
				_ = unix.Close(int(binary.NativeEndian.Uint32(body)))
			}
		}
	}
	if flags&unix.MSG_CTRUNC != 0 || len(control.Files) > maxFiles {
		return UnixControl{}, fmt.Errorf("Unix message control exceeds %d files: %w", maxFiles, unix.EMSGSIZE)
	}
	return control, nil
}
