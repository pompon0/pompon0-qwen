//go:build linux

package ns

import (
	"fmt"
	"math"
	"os"
	"os/user"
	"strconv"
	"strings"
)

// User holds a UID and GID as uint32, matching Linux's unsigned uid_t and gid_t.
type User struct {
	UID, GID uint32
}

// Username identifies an account by name in passwd and group files.
type Username string

// Verify rejects empty names and characters that would break account records.
func (name Username) Verify() error {
	if name == "" || strings.ContainsAny(string(name), ":\x00\r\n") {
		return fmt.Errorf("invalid username %q", name)
	}
	return nil
}

// LookupUsername finds the account name for the UID through the system user database.
func (u User) LookupUsername() (Username, error) {
	uid := strconv.FormatUint(uint64(u.UID), 10)
	account, err := user.LookupId(uid)
	if err != nil {
		return "", fmt.Errorf("LookupId(%s): %w", uid, err)
	}
	name := Username(account.Username)
	if err := name.Verify(); err != nil {
		return "", err
	}
	return name, nil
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

// GIDRange is an inclusive range of Linux group IDs.
type GIDRange struct {
	Low, High uint32
}

// AllGIDs returns the smallest range containing all mapped GIDs in the
// current user namespace. The range may include gaps between mappings.
func AllGIDs() (GIDRange, error) {
	const path = "/proc/thread-self/gid_map"
	data, err := os.ReadFile(path)
	if err != nil {
		return GIDRange{}, fmt.Errorf("ReadFile(%s): %w", path, err)
	}
	gids := GIDRange{Low: math.MaxUint32}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return GIDRange{}, fmt.Errorf("invalid GID mapping %q", strings.TrimSpace(line))
		}
		first, firstErr := strconv.ParseUint(fields[0], 10, 32)
		count, countErr := strconv.ParseUint(fields[2], 10, 32)
		if firstErr != nil || countErr != nil || count == 0 || first+count > math.MaxUint32 {
			return GIDRange{}, fmt.Errorf("invalid GID mapping %q", strings.TrimSpace(line))
		}
		gids.Low = min(gids.Low, uint32(first))
		gids.High = max(gids.High, uint32(first+count-1))
	}
	if gids.Low == math.MaxUint32 {
		return GIDRange{}, fmt.Errorf("no GIDs mapped in %s", path)
	}
	return gids, nil
}
