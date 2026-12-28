package entrypoint

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

type testMessage struct{ Text string }

var echoEntrypoint = Register(echo)

func echo(_ context.Context, request testMessage, files []*os.File) (Response[testMessage], []*os.File, error) {
	if len(files) != 2 {
		return Response[testMessage]{}, nil, fmt.Errorf("want two input files, got %d", len(files))
	}
	reply := request
	for _, file := range files {
		var part string
		if err := json.NewDecoder(file).Decode(&part); err != nil {
			return Response[testMessage]{}, nil, err
		}
		reply.Text += part
	}
	file, err := openJSON(reply.Text)
	if err != nil {
		return Response[testMessage]{}, nil, err
	}
	return Response[testMessage]{JSON: reply}, []*os.File{file}, nil
}

func TestMain(m *testing.M) {
	if status, handled := Run(); handled {
		os.Exit(status)
	}
	os.Exit(m.Run())
}

func TestRunConsumesExplicitMode(t *testing.T) {
	t.Setenv(Environment, "")
	if status, handled := Run(); status != 1 || !handled {
		t.Fatalf("Run with an empty mode = %d, %t, want 1, true", status, handled)
	}
	if status, handled := Run(); status != 0 || handled {
		t.Fatalf("Run without a mode = %d, %t, want 0, false", status, handled)
	}
}

func TestEntrypointTransfersJSONAndFiles(t *testing.T) {
	var inputs []*os.File
	defer func() { CloseFiles(inputs) }()
	for _, part := range []string{"second ", "third"} {
		file, err := openJSON(part)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, file)
	}
	reply, files, err := echoEntrypoint.Run(t.Context(), testMessage{Text: "first "}, inputs, func(cmd *exec.Cmd) {
		if len(cmd.ExtraFiles) != 1 {
			t.Errorf("inherited %d descriptors, want one socket", len(cmd.ExtraFiles))
		}
		cmd.Stderr = os.Stderr
	})
	if err != nil {
		t.Fatal(err)
	}
	defer CloseFiles(files)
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
