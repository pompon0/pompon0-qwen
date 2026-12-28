package entrypoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// Linux permits up to 253 descriptors in one SCM_RIGHTS message.
const maxMessageFiles = 253

// send sends one packet. Its first descriptor contains the JSON value,
// and the remaining descriptors are the supplied files.
func send(socket *os.File, value any, files []*os.File) error {
	jsonFile, err := openJSON(value)
	if err != nil {
		return err
	}
	defer jsonFile.Close()
	fds := make([]int, 1, 1+len(files))
	fds[0] = int(jsonFile.Fd())
	for _, file := range files {
		fds = append(fds, int(file.Fd()))
	}
	err = unix.Sendmsg(int(socket.Fd()), []byte{0}, unix.UnixRights(fds...), nil, unix.MSG_NOSIGNAL|unix.MSG_DONTWAIT)
	runtime.KeepAlive(socket)
	runtime.KeepAlive(files)
	if err != nil {
		return fmt.Errorf("Sendmsg(entry point message): %w", err)
	}
	return nil
}

// receive reads a queued packet and transfers ownership of the returned files
// to the caller.
func receive[T any](socket *os.File) (_ T, _ []*os.File, err error) {
	var zero T
	var data [1]byte
	control := make([]byte, unix.CmsgSpace(4*maxMessageFiles))
	n, oob, flags, _, err := unix.Recvmsg(int(socket.Fd()), data[:], control, unix.MSG_CMSG_CLOEXEC|unix.MSG_DONTWAIT)
	runtime.KeepAlive(socket)
	if err != nil {
		return zero, nil, fmt.Errorf("Recvmsg(entry point message): %w", err)
	}
	messages, err := unix.ParseSocketControlMessage(control[:oob])
	if err != nil {
		return zero, nil, fmt.Errorf("ParseSocketControlMessage(entry point message): %w", err)
	}
	var files []*os.File
	defer func() {
		if err != nil {
			CloseFiles(files)
		}
	}()
	for _, message := range messages {
		fds, err := unix.ParseUnixRights(&message)
		if err != nil {
			return zero, nil, fmt.Errorf("ParseUnixRights(entry point message): %w", err)
		}
		for _, fd := range fds {
			files = append(files, os.NewFile(uintptr(fd), "entry point message"))
		}
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return zero, nil, errors.New("truncated entry point message")
	}
	if n != 1 || data[0] != 0 || len(files) == 0 {
		return zero, nil, errors.New("entry point message is missing the JSON descriptor")
	}
	value, err := decodeJSON[T](files[0])
	if err != nil {
		return zero, nil, err
	}
	files[0].Close()
	return value, files[1:], nil
}

// openJSON writes an encoded value to a descriptor that can travel with the
// other message descriptors.
func openJSON(value any) (*os.File, error) {
	fd, err := unix.MemfdCreate("qwen-box-invocation", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("MemfdCreate(entry point JSON): %w", err)
	}
	file := os.NewFile(uintptr(fd), "qwen-box-invocation")
	if err := json.NewEncoder(file).Encode(value); err != nil {
		file.Close()
		return nil, fmt.Errorf("Encode(entry point JSON): %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		return nil, fmt.Errorf("Seek(entry point JSON): %w", err)
	}
	return file, nil
}

func decodeJSON[T any](file *os.File) (T, error) {
	var value T
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, fmt.Errorf("Decode(%s): %w", file.Name(), err)
	}
	return value, nil
}

// CloseFiles releases the descriptors returned by an entry point.
func CloseFiles(files []*os.File) {
	for _, file := range files {
		file.Close()
	}
}
