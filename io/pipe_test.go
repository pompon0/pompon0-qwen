package io

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestNewPipe(t *testing.T) {
	reader, writer, err := NewPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if n, err := writer.Write(ctx, []byte{7}); n != 1 || err != nil {
		t.Fatalf("Write returned %d, %v", n, err)
	}
	writer.Close()
	var data [1]byte
	if n, err := reader.Read(ctx, data[:]); n != 1 || err != nil || data[0] != 7 {
		t.Fatalf("Read returned %d, %v, data %v", n, err, data)
	}
	if n, err := reader.Read(ctx, data[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read after draining pipe returned %d, %v, want EOF", n, err)
	}
}

func testPipe(t *testing.T, write bool) (Pipe, *os.File) {
	t.Helper()
	var pair [2]int
	if err := unix.Pipe2(pair[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	if write {
		pair[0], pair[1] = pair[1], pair[0]
	}
	peer := os.NewFile(uintptr(pair[1]), "pipe peer")
	t.Cleanup(func() { _ = peer.Close() })
	pipe, err := PipeFromFD(pair[0])
	_ = unix.Close(pair[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pipe.Close)
	return pipe, peer
}

func TestPipeReadCancellationKeepsPipeOpen(t *testing.T) {
	pipe, writer := testPipe(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	var data [1]byte
	if n, err := pipe.Read(ctx, data[:]); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked Read returned %d, %v", n, err)
	}

	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := writer.Write([]byte{7}); err != nil {
		t.Fatal(err)
	}
	if n, err := pipe.Read(ctx, data[:]); n != 1 || err != nil || data[0] != 7 {
		t.Fatalf("Read after cancellation returned %d, %v, data %v", n, err, data)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := pipe.Read(ctx, data[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read after writer closed returned %d, %v", n, err)
	}
}

func TestPipeWriteCancellationPreservesPartialCount(t *testing.T) {
	pipe, reader := testPipe(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	data := make([]byte, 1<<20)
	n, err := pipe.Write(ctx, data)
	if n <= 0 || n >= len(data) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked Write returned %d, %v", n, err)
	}
	if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(reader, data[:n]); err != nil {
		t.Fatal(err)
	}

	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if n, err := pipe.Write(ctx, []byte{9}); n != 1 || err != nil {
		t.Fatalf("Write after cancellation returned %d, %v", n, err)
	}
	var next [1]byte
	if _, err := io.ReadFull(reader, next[:]); err != nil || next[0] != 9 {
		t.Fatalf("read from original pipe: %d, %v", next[0], err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := pipe.Write(ctx, []byte{9}); n != 0 || !errors.Is(err, unix.EPIPE) {
		t.Fatalf("Write after reader closed returned %d, %v", n, err)
	}
}

func TestPipeRejectsBlockingDescriptorWithoutChangingFlags(t *testing.T) {
	var pair [2]int
	if err := unix.Pipe2(pair[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[1])
	reader := os.NewFile(uintptr(pair[0]), "blocking pipe")
	defer reader.Close()
	if _, err := PipeFromFD(pair[0]); err == nil {
		t.Fatal("PipeFromFD accepted a blocking descriptor")
	}
	flags, err := unix.FcntlInt(uintptr(pair[0]), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_NONBLOCK != 0 {
		t.Fatalf("original descriptor flags: %#x, %v", flags, err)
	}
}
