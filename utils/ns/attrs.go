package ns

import (
	"fmt"
	"math"
	"syscall"
)

// RootAttrs maps the caller's IDs to zero, as required by crun.
func RootAttrs(user User, flags uintptr) (*syscall.SysProcAttr, error) {
	if err := user.Verify(); err != nil {
		return nil, fmt.Errorf("Verify(namespace user): %w", err)
	}
	// Go writes SysProcIDMap.HostID as signed decimal, so guard the int conversion.
	if uint64(user.UID) > math.MaxInt {
		return nil, fmt.Errorf("UID %d exceeds Go's int range for namespace mappings", user.UID)
	}
	if uint64(user.GID) > math.MaxInt {
		return nil, fmt.Errorf("GID %d exceeds Go's int range for namespace mappings", user.GID)
	}
	return &syscall.SysProcAttr{
		Cloneflags:  flags,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: int(user.UID), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: int(user.GID), Size: 1}},
	}, nil
}
