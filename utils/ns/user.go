//go:build linux

package ns

import "os"

// User holds a UID and GID.
type User struct {
	UID, GID int
}

// GetUser returns the caller's UID and GID in the current user namespace.
func GetUser() User {
	return User{UID: os.Getuid(), GID: os.Getgid()}
}
