package main

type logOrigin string

const (
	hostLogOrigin      logOrigin = "host"
	launcherLogOrigin  logOrigin = "launcher"
	containerLogOrigin logOrigin = "container"
)
