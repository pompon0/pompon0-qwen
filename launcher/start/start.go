// Package start starts the setup launcher from the public qwen-box command.
package start

import (
	"context"
	"log"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/internal/process"
	"github.com/pompon0/pompon0-qwen/launcher"
	"github.com/pompon0/pompon0-qwen/launcher/request"
	"github.com/pompon0/pompon0-qwen/utils/ns"
)

// Run executes the public CLI and returns its exit status.
func Run(arguments []string) int {
	if err := process.MarkInheritedFilesCloseOnExec(); err != nil {
		log.Printf("%v", err)
		return 1
	}
	var status int
	err := process.RunInterruptible(context.Background(), func(ctx context.Context) error {
		var err error
		status, err = run(ctx, arguments)
		return err
	})
	if err == nil {
		return status
	}
	code, ok := process.ExitCode(err)
	if !ok {
		code = 1
	}
	// The launcher already reports errors before it exits.
	switch err.(type) {
	case *exec.ExitError, process.SignalError, entrypoint.HandlerError:
	default:
		log.Printf("%v", err)
	}
	return code
}

// run forwards the original arguments to the setup launcher and waits for it.
func run(ctx context.Context, arguments []string) (int, error) {
	user := ns.GetUser()
	attrs, err := ns.RootAttrs(user, syscall.CLONE_NEWUSER|syscall.CLONE_NEWNS)
	if err != nil {
		return 0, err
	}
	args := make([]request.Argument, len(arguments))
	for i, arg := range arguments {
		args[i] = request.Argument(arg)
	}
	response, files, err := launcher.Entrypoint.Launch(ctx, request.Launch{User: user, Arguments: args}, nil, func(ctx context.Context, call entrypoint.Call) error {
		cmd := call.Command(ctx)
		cmd.SysProcAttr = attrs
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		// Leave time for the supervisor to reap crun and run its cleanup command.
		cmd.WaitDelay = 40 * time.Second
		return cmd.Run()
	})
	for _, file := range files {
		file.Close()
	}
	return response.ExitCode, err
}
