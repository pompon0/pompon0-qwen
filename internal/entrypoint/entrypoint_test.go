package entrypoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"github.com/pompon0/pompon0-qwen/utils/unixconn"
	"golang.org/x/sys/unix"
)

type testMessage struct{ Text string }

type echo struct{}
type alternateEcho struct{ echo }

var echoEntrypoint = Register(echo{})
var _ = Register(&alternateEcho{})

func (echo) Handle(_ context.Context, request testMessage, files []*os.File) (testMessage, []*os.File, error) {
	if len(files) != 2 {
		return testMessage{}, nil, fmt.Errorf("want two input files, got %d", len(files))
	}
	reply := request
	for _, file := range files {
		var part string
		if err := json.NewDecoder(file).Decode(&part); err != nil {
			return testMessage{}, nil, err
		}
		reply.Text += part
	}
	file, err := testJSONPipe(reply.Text)
	if err != nil {
		return testMessage{}, nil, err
	}
	return reply, []*os.File{file}, nil
}

func testJSONPipe(value string) (*os.File, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	err = json.NewEncoder(writer).Encode(value)
	writer.Close()
	if err != nil {
		reader.Close()
		return nil, err
	}
	return reader, nil
}

func TestMain(m *testing.M) {
	if status, handled := Run(context.Background()); handled {
		os.Exit(status)
	}
	os.Exit(m.Run())
}

func TestRunIgnoresUnrelatedFD3(t *testing.T) {
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^$")
	cmd.ExtraFiles = []*os.File{file}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("normal startup with /dev/null on FD 3: %v, %s", err, output)
	}
}

func TestEntrypointReturnsErrorWhenChildDoesNotAccept(t *testing.T) {
	runErr := errors.New("child failed to start")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := echoEntrypoint.Launch(ctx, testMessage{}, nil, func(context.Context, Call) error {
		return runErr
	})
	if !errors.Is(err, runErr) {
		t.Fatalf("entry point returned %v, want %v", err, runErr)
	}
}

type waitRequest struct{}
type waitResponse struct{}
type releaseRequest struct{}
type releaseResponse struct{}

type waitForRelease struct{}
type release struct{}

var waitEntrypoint = Register(waitForRelease{})
var releaseEntrypoint = Register(release{})

func (waitForRelease) Handle(_ context.Context, _ waitRequest, files []*os.File) (waitResponse, []*os.File, error) {
	if _, err := files[0].Write([]byte{1}); err != nil {
		return waitResponse{}, nil, err
	}
	var data [1]byte
	_, err := io.ReadFull(files[1], data[:])
	return waitResponse{}, nil, err
}

func (release) Handle(_ context.Context, _ releaseRequest, files []*os.File) (releaseResponse, []*os.File, error) {
	_, err := files[0].Write([]byte{1})
	return releaseResponse{}, nil, err
}

func TestEntrypointServesConcurrentEndpoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	readyReader, readyWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyReader.Close()
	defer readyWriter.Close()
	releaseReader, releaseWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseReader.Close()
	defer releaseWriter.Close()
	if err := readyReader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	taskStarted := make(chan struct{})
	err = WithChild(ctx, func(ctx context.Context, call Call) error {
		if _, _, err := utils.RecvOrClosed(ctx, taskStarted); err != nil {
			return err
		}
		return call.Command(ctx).Run()
	}, func(ctx context.Context, child unixconn.Addr) error {
		close(taskStarted)
		_, files, err := echoEntrypoint.Call(ctx, child, testMessage{}, nil)
		closeFiles(files)
		if _, ok := errors.AsType[HandlerError](err); !ok {
			return fmt.Errorf("echo without input files returned %v, want a handler error", err)
		}
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.Spawn(func() error {
				_, files, err := waitEntrypoint.Call(ctx, child, waitRequest{}, []*os.File{readyWriter, releaseReader})
				closeFiles(files)
				return err
			})
			var data [1]byte
			if _, err := io.ReadFull(readyReader, data[:]); err != nil {
				return err
			}
			_, files, err := releaseEntrypoint.Call(ctx, child, releaseRequest{}, []*os.File{releaseWriter})
			closeFiles(files)
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestEntrypointTransfersJSONAndFiles(t *testing.T) {
	var inputs []*os.File
	defer func() { closeFiles(inputs) }()
	for _, part := range []string{"second ", "third"} {
		file, err := testJSONPipe(part)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, file)
	}
	reply, files, err := echoEntrypoint.Run(t.Context(), testMessage{Text: "first "}, inputs, func(cmd *exec.Cmd) {
		if !slices.Contains(cmd.Env, endpointEnvVar+"=3") {
			t.Error("invocation environment does not identify listener FD 3")
		}
		if len(cmd.ExtraFiles) != 1 {
			t.Errorf("inherited %d extra descriptors, want one socket", len(cmd.ExtraFiles))
		} else if listening, err := unix.GetsockoptInt(int(cmd.ExtraFiles[0].Fd()), unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || listening != 1 {
			t.Errorf("socket should already be listening before launch: %d, %v", listening, err)
		}
		cmd.ExtraFiles = append([]*os.File{inputs[0]}, cmd.ExtraFiles...)
		cmd.Env = append(cmd.Env, endpointEnvVar+"=4")
		cmd.Stderr = os.Stderr
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFiles(files)
	if reply.Text != "first second third" || len(files) != 1 {
		t.Fatalf("got reply %q with %d files", reply.Text, len(files))
	}
	var text string
	if err := json.NewDecoder(files[0]).Decode(&text); err != nil || text != reply.Text {
		t.Fatalf("got response file %q, %v", text, err)
	}
	for _, input := range inputs {
		if _, err := input.Stat(); err != nil {
			t.Fatalf("caller lost its input descriptor: %v", err)
		}
	}
}
