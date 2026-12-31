package unixconn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	qio "github.com/pompon0/pompon0-qwen/io"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// send attaches the files to a one-byte marker, then writes the JSON and
// closes the write half to mark the end of the message.
func send[T any](ctx context.Context, socket *qio.UnixConn, value T, files []*os.File) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("Marshal(socket API JSON): %w", err)
	}
	n, err := socket.WriteMsg(ctx, []byte{0}, qio.UnixControl{Files: files}, utils.None[net.UnixAddr]())
	if err != nil {
		return fmt.Errorf("WriteMsg(socket API): %w", err)
	}
	if n != 1 {
		return fmt.Errorf("WriteMsg(socket API): %w", io.ErrShortWrite)
	}
	if _, err := socket.Write(ctx, data); err != nil {
		return fmt.Errorf("Write(socket API JSON): %w", err)
	}
	if err := socket.CloseWrite(); err != nil {
		return fmt.Errorf("CloseWrite(socket API): %w", err)
	}
	return nil
}

// recv reads a descriptor marker and one JSON value. The caller owns the
// files on success.
func recv[T any](ctx context.Context, socket *qio.UnixConn) (_ T, _ []*os.File, err error) {
	var zero T
	var marker [1]byte
	n, control, flags, _, err := socket.ReadMsg(ctx, marker[:], qio.MaxMessageFiles)
	if err != nil {
		return zero, nil, fmt.Errorf("ReadMsg(socket API): %w", err)
	}
	defer func() {
		if err != nil {
			closeFiles(control.Files)
		}
	}()
	if flags&unix.MSG_TRUNC != 0 {
		return zero, nil, errors.New("truncated socket API marker")
	}
	if n != 1 || marker[0] != 0 {
		return zero, nil, errors.New("socket API message is missing the descriptor marker")
	}

	data, err := io.ReadAll(socketReader{ctx, socket})
	if err != nil {
		return zero, nil, fmt.Errorf("ReadAll(socket API JSON): %w", err)
	}
	var value T
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return zero, nil, fmt.Errorf("Decode(socket API JSON): %w", err)
	}
	if len(bytes.Trim(data[decoder.InputOffset():], " \t\r\n")) != 0 {
		return zero, nil, errors.New("unexpected data after socket API JSON")
	}
	return value, control.Files, nil
}

// closeFiles releases a list of descriptors.
func closeFiles(files []*os.File) {
	for _, file := range files {
		file.Close()
	}
}

// socketReader binds a request's context to stream reads.
type socketReader struct {
	ctx    context.Context
	socket *qio.UnixConn
}

func (s socketReader) Read(data []byte) (int, error) { return s.socket.Read(s.ctx, data) }
