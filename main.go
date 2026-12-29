//go:build linux

package main

import (
	"context"
	"log"
	"os"

	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/launcher/start"
)

func main() {
	log.SetPrefix("origin=host ")
	if status, handled := entrypoint.Run(context.Background()); handled {
		os.Exit(status)
	}
	os.Exit(start.Run(os.Args[1:]))
}
