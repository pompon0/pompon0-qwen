package main

import (
	"context"
	"log/slog"
)

type logOrigin string

const (
	hostLogOrigin      logOrigin = "host"
	launcherLogOrigin  logOrigin = "launcher"
	containerLogOrigin logOrigin = "container"
)

type loggerContextKey struct{}

// withLogger sets the logger for this invocation and its child contexts.
func withLogger(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerContextKey{}, logger)
}

// loggerFromContext returns the invocation logger or the process default.
func loggerFromContext(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(loggerContextKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}
