package terminal

import (
	"errors"
	"fmt"
	"os"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// Terminal holds stdin, stdout, and stderr in descriptor order.
type Terminal [3]*os.File

// FilesystemID is the st_dev value that identifies the filesystem containing an inode.
type FilesystemID uint64

// ReadDevPtsFilesystemID verifies that /dev/pts is a devpts filesystem and returns its st_dev.
func ReadDevPtsFilesystemID() (FilesystemID, error) {
	const path = "/dev/pts"
	var filesystem unix.Statfs_t
	if err := unix.Statfs(path, &filesystem); err != nil {
		return 0, fmt.Errorf("Statfs(%s): %w", path, err)
	}
	if filesystem.Type != unix.DEVPTS_SUPER_MAGIC {
		return 0, errors.New("/dev/pts must be a devpts filesystem")
	}
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return 0, fmt.Errorf("Stat(%s): %w", path, err)
	}
	return FilesystemID(stat.Dev), nil
}

// StdTerminal returns the process's standard files.
func StdTerminal() Terminal {
	return Terminal{os.Stdin, os.Stdout, os.Stderr}
}

// Get validates all three streams and returns the first terminal, if present.
// Terminal-backed streams must refer to the same device.
func (t Terminal) Get() (utils.Option[*os.File], error) {
	first := utils.None[*os.File]()
	var device utils.Option[os.FileInfo]
	for slot, file := range t {
		tty, err := VerifyStream(file)
		if err != nil {
			return utils.None[*os.File](), fmt.Errorf("VerifyStream(stdio slot %d): %w", slot, err)
		}
		if !tty {
			continue
		}
		info, err := file.Stat()
		if err != nil {
			return utils.None[*os.File](), fmt.Errorf("Stat(terminal stdio slot %d): %w", slot, err)
		}
		if original, present := device.Get(); present {
			if !os.SameFile(original, info) {
				return utils.None[*os.File](), errors.New("standard streams refer to different terminals")
			}
			continue
		}
		device = utils.Some(info)
		first = utils.Some(file)
	}
	return first, nil
}

// IsTerminalFD reports whether fd refers to a terminal.
func IsTerminalFD(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

// isTerminal checks the descriptor without changing its status flags.
func isTerminal(file *os.File) bool {
	conn, err := file.SyscallConn()
	if err != nil {
		return false
	}
	var terminal bool
	err = conn.Control(func(fd uintptr) {
		terminal = IsTerminalFD(int(fd))
	})
	return err == nil && terminal
}

// enableRawInput returns a restore function for the original terminal mode.
func enableRawInput(file *os.File) (func() error, error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	var restore func() error
	var modeErr error
	if err := conn.Control(func(fd uintptr) {
		original, err := unix.IoctlGetTermios(int(fd), unix.TCGETS)
		if err != nil {
			modeErr = fmt.Errorf("TCGETS: %w", err)
			return
		}
		raw := *original
		rawTerminalInput(&raw)
		if raw == *original {
			restore = func() error { return nil }
			return
		}
		if err := unix.IoctlSetTermios(int(fd), unix.TCSETS, &raw); err != nil {
			modeErr = fmt.Errorf("TCSETS: %w", err)
			return
		}
		restore = func() error {
			var restoreErr error
			if err := conn.Control(func(fd uintptr) {
				restoreErr = unix.IoctlSetTermios(int(fd), unix.TCSETS, original)
			}); err != nil {
				return err
			}
			return restoreErr
		}
	}); err != nil {
		return nil, err
	}
	return restore, modeErr
}

// rawTerminalInput disables line processing and echo for terminal input.
func rawTerminalInput(mode *unix.Termios) {
	mode.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	mode.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	mode.Cflag = mode.Cflag&^(unix.CSIZE|unix.PARENB) | unix.CS8
	mode.Cc[unix.VMIN], mode.Cc[unix.VTIME] = 1, 0
}
