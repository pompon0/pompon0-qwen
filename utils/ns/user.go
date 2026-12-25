//go:build linux

package ns

import (
	"fmt"
	"math"
	"os"
)

// User holds a UID and GID as uint32, matching Linux's unsigned uid_t and gid_t.
type User struct {
	UID, GID uint32
}

// Verify rejects the all-bits-set ID that Linux reserves as the -1 sentinel.
func (u User) Verify() error {
	if u.UID == math.MaxUint32 {
		return fmt.Errorf("invalid UID %d", u.UID)
	}
	if u.GID == math.MaxUint32 {
		return fmt.Errorf("invalid GID %d", u.GID)
	}
	return nil
}

// GetUser returns the caller's UID and GID in the current user namespace.
func GetUser() User {
	// On 32-bit Go, the signed int result can have its high bit set.
	return User{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
}
