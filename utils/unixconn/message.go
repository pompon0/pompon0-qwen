package unixconn

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// Linux permits up to 253 descriptors in one SCM_RIGHTS message.
const maxMessageFiles = 253

// send attaches the files to a one-byte marker, then writes one JSON value.
// The encoder's trailing newline terminates values that need a delimiter.
func send(socket *net.UnixConn, value any, files []*os.File) error {
	if len(files) > maxMessageFiles {
		return fmt.Errorf("socket message has %d files, maximum is %d", len(files), maxMessageFiles)
	}
	var control []byte
	if len(files) != 0 {
		fds := make([]int, 0, len(files))
		for _, file := range files {
			fds = append(fds, int(file.Fd()))
		}
		control = unix.UnixRights(fds...)
	}
	n, oob, err := socket.WriteMsgUnix([]byte{0}, control, nil)
	runtime.KeepAlive(files)
	if err != nil {
		return fmt.Errorf("WriteMsgUnix(socket API): %w", err)
	}
	if n != 1 || oob != len(control) {
		return fmt.Errorf("WriteMsgUnix(socket API): %w", io.ErrShortWrite)
	}
	if err := json.NewEncoder(socket).Encode(value); err != nil {
		return fmt.Errorf("Encode(socket API JSON): %w", err)
	}
	return nil
}

// receive reads a descriptor marker and one JSON value. The caller owns the
// files on success.
func receive[T any](socket *net.UnixConn) (_ T, _ []*os.File, err error) {
	var zero T
	var marker [1]byte
	control := make([]byte, unix.CmsgSpace(4*maxMessageFiles))
	n, oob, flags, _, err := socket.ReadMsgUnix(marker[:], control)
	if err != nil {
		return zero, nil, fmt.Errorf("ReadMsgUnix(socket API): %w", err)
	}
	messages, err := unix.ParseSocketControlMessage(control[:oob])
	if err != nil {
		return zero, nil, fmt.Errorf("ParseSocketControlMessage(socket API): %w", err)
	}
	var files []*os.File
	defer func() {
		if err != nil {
			closeFiles(files)
		}
	}()
	for _, message := range messages {
		fds, err := unix.ParseUnixRights(&message)
		if err != nil {
			return zero, nil, fmt.Errorf("ParseUnixRights(socket API): %w", err)
		}
		for _, fd := range fds {
			files = append(files, os.NewFile(uintptr(fd), "socket API message"))
		}
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return zero, nil, errors.New("truncated socket API marker")
	}
	if n != 1 || marker[0] != 0 {
		return zero, nil, errors.New("socket API message is missing the descriptor marker")
	}

	var value T
	decoder := json.NewDecoder(socket)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return zero, nil, fmt.Errorf("Decode(socket API JSON): %w", err)
	}
	return value, files, nil
}

// closeFiles releases a list of descriptors.
func closeFiles(files []*os.File) {
	for _, file := range files {
		file.Close()
	}
}
