package io

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// global holds descriptor registrations for the process lifetime.
var global = func() *registry {
	epollFD, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		panic(fmt.Errorf("EpollCreate1(): %w", err))
	}
	if err := unix.SetNonblock(epollFD, true); err != nil {
		panic(fmt.Errorf("SetNonblock(epoll): %w", err))
	}
	reg := &registry{epollFD: epollFD}
	reg.pages.Store(new(entryDirectory))
	go reg.run(epollFD)
	return reg
}()

const entriesPerPage = 256

type entrySlot = atomic.Pointer[file]
type entryPage [entriesPerPage]entrySlot
type entryDirectory []*entryPage

type registry struct {
	epollFD int

	growMu sync.Mutex
	pages  atomic.Pointer[entryDirectory]
}

func (pages entryDirectory) slot(descriptor int) utils.Option[*entrySlot] {
	if descriptor < 0 || descriptor/entriesPerPage >= len(pages) {
		return utils.None[*entrySlot]()
	}
	page := pages[descriptor/entriesPerPage]
	if page == nil {
		return utils.None[*entrySlot]()
	}
	return utils.Some(&page[descriptor%entriesPerPage])
}

func (reg *registry) slot(descriptor int) *entrySlot {
	if slot, ok := reg.pages.Load().slot(descriptor).Get(); ok {
		return slot
	}

	reg.growMu.Lock()
	defer reg.growMu.Unlock()
	pages := *reg.pages.Load()
	if slot, ok := pages.slot(descriptor).Get(); ok {
		return slot
	}

	index := descriptor / entriesPerPage
	size := len(pages)
	if index >= len(pages) {
		size = max(index+1, size*2)
	}
	// Published directories are immutable. Reuse existing pages so cached
	// directories still see changes to existing slots after growth.
	updated := make(entryDirectory, size)
	copy(updated, pages)
	page := new(entryPage)
	updated[index] = page
	reg.pages.Store(&updated)
	return &page[descriptor%entriesPerPage]
}

func (reg *registry) run(epollFD int) {
	// The epoll descriptor itself is readable when it has queued events.
	file := os.NewFile(uintptr(epollFD), "descriptor epoll")
	raw, err := file.SyscallConn()
	if err != nil {
		panic(fmt.Errorf("SyscallConn(epoll): %w", err))
	}
	pages := *reg.pages.Load()
	var events [64]unix.EpollEvent
	for {
		var n int
		var waitErr error
		err := raw.Read(func(fd uintptr) bool {
			for {
				n, waitErr = unix.EpollWait(int(fd), events[:], 0)
				if waitErr != unix.EINTR {
					return n != 0 || waitErr != nil
				}
			}
		})
		if err != nil {
			panic(fmt.Errorf("Read(epoll): %w", err))
		}
		if waitErr != nil {
			panic(fmt.Errorf("EpollWait(): %w", waitErr))
		}

		for _, event := range events[:n] {
			descriptor := int(event.Fd)
			slot, ok := pages.slot(descriptor).Get()
			if !ok {
				// Growth preserves existing pages, so only a miss needs a refresh.
				pages = *reg.pages.Load()
				slot, ok = pages.slot(descriptor).Get()
				if !ok {
					continue
				}
			}
			entry := slot.Load()
			// A stale event may wake a reused descriptor. The waiter always
			// retries its syscall before treating readiness as a result.
			if entry == nil {
				continue
			}
			entry.notify(event.Events)
		}
	}
}

func (reg *registry) add(descriptor int) (*file, error) {
	slot := reg.slot(descriptor)
	entry := &file{
		descriptor:     descriptor,
		readDirection:  newDirectionState(),
		writeDirection: newDirectionState(),
	}
	// epoll can report readiness as soon as the descriptor is added.
	if !slot.CompareAndSwap(nil, entry) {
		return nil, fmt.Errorf("descriptor %d already registered: %w", descriptor, unix.EEXIST)
	}
	event := unix.EpollEvent{
		Events: unix.EPOLLIN | unix.EPOLLOUT | unix.EPOLLRDHUP | unix.EPOLLET,
		Fd:     int32(descriptor),
	}
	if err := unix.EpollCtl(reg.epollFD, unix.EPOLL_CTL_ADD, descriptor, &event); err != nil {
		slot.Store(nil)
		return nil, fmt.Errorf("EpollCtl(ADD descriptor): %w", err)
	}
	return entry, nil
}
