//go:build linux

package ns

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"

	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"github.com/pompon0/pompon0-qwen/utils"
	"golang.org/x/sys/unix"
)

// NetNS identifies a Linux network namespace held until the process exits.
type NetNS struct {
	fd   int
	path utils.AbsPath
}

// NewNetNS creates a network namespace owned by the caller's user namespace
// and brings up loopback. It also enables unprivileged ping sockets for mapped
// GIDs when /proc/sys is writable. It requires CAP_SYS_ADMIN to create the
// namespace and CAP_NET_ADMIN within it for setup. It dedicates an OS thread
// to the namespace for the lifetime of the process.
func NewNetNS() (NetNS, error) {
	type result struct {
		ns  NetNS
		err error
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			done <- result{err: fmt.Errorf("Unshare(network namespace): %w", err)}
			return
		}
		if err := enableLoopback(); err != nil {
			done <- result{err: fmt.Errorf("enableLoopback(): %w", err)}
			return
		}
		gids, err := AllGIDs()
		if err != nil {
			done <- result{err: fmt.Errorf("AllGIDs(): %w", err)}
			return
		}
		if err := setPingGroupRange(gids); err != nil {
			if !errors.Is(err, unix.EROFS) {
				done <- result{err: err}
				return
			}
			// A nested launcher can inherit a read-only /proc/sys mount.
			slog.Debug("cannot enable unprivileged ping sockets on read-only procfs")
		}
		const threadNS = "/proc/thread-self/ns/net"
		fd, err := unix.Open(threadNS, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			done <- result{err: fmt.Errorf("Open(%s): %w", threadNS, err)}
			return
		}
		const proc utils.AbsPath = "/proc"
		path := proc.Join(fmt.Sprintf("%d/task/%d/ns/net", os.Getpid(), unix.Gettid()))
		done <- result{ns: NetNS{fd: fd, path: path}}
		// Keep the holder thread's proc path usable by other processes.
		select {}
	}()
	res := <-done
	return res.ns, res.err
}

// Path returns the namespace holder's proc path, valid until process exit.
func (n NetNS) Path() utils.AbsPath { return n.path }

// run executes f on a dedicated thread in the network namespace. The handler
// must not spawn goroutines, which run independently of this thread's namespace.
// Go retires the thread when f returns.
func (n NetNS) run(f func() error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Setns(n.fd, unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			done <- fmt.Errorf("Setns(network namespace): %w", err)
			return
		}
		done <- f()
	}()
	return <-done
}

// Start launches cmd in the network namespace. The caller waits for it normally.
func (n NetNS) Start(cmd *exec.Cmd) error {
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Pdeathsig != 0 {
		return fmt.Errorf("NetNS.Start cannot use Pdeathsig because the starting thread can exit immediately")
	}
	return n.run(cmd.Start)
}

// enableLoopback brings up the loopback interface in the calling thread's namespace.
func enableLoopback() error {
	link, err := net.InterfaceByName("lo")
	if err != nil {
		return fmt.Errorf("InterfaceByName(lo): %w", err)
	}
	conn, err := netlink.Dial(unix.NETLINK_ROUTE, &netlink.Config{})
	if err != nil {
		return fmt.Errorf("Dial(NETLINK_ROUTE): %w", err)
	}
	defer conn.Close()
	data, err := binary.Append(nil, binary.NativeEndian, unix.IfInfomsg{
		Index: int32(link.Index), Flags: unix.IFF_UP, Change: unix.IFF_UP,
	})
	if err != nil {
		return fmt.Errorf("Append(IfInfomsg): %w", err)
	}
	_, err = conn.Execute(netlink.Message{
		Header: netlink.Header{Type: unix.RTM_NEWLINK, Flags: netlink.Request | netlink.Acknowledge},
		Data:   data,
	})
	if err != nil {
		return fmt.Errorf("Execute(RTM_NEWLINK lo up): %w", err)
	}
	return nil
}

// setPingGroupRange configures ping sockets in the calling thread's namespace.
func setPingGroupRange(gids GIDRange) error {
	const path = "/proc/sys/net/ipv4/ping_group_range"
	if err := os.WriteFile(path, fmt.Appendf(nil, "%d %d\n", gids.Low, gids.High), 0o600); err != nil {
		return fmt.Errorf("WriteFile(ping_group_range): %w", err)
	}
	return nil
}

// OpenNFTables opens a connection bound to the namespace. The caller must
// close it with CloseLasting.
func (n NetNS) OpenNFTables() (*nftables.Conn, error) {
	var conn *nftables.Conn
	if err := n.run(func() error {
		var err error
		conn, err = nftables.New(nftables.AsLasting())
		return err
	}); err != nil {
		return nil, fmt.Errorf("OpenNFTables(): %w", err)
	}
	return conn, nil
}

// NetworkInterface describes a link and the namespace's default routes.
type NetworkInterface struct {
	Index         int
	Flags         net.Flags
	Addresses     []netip.Prefix
	DefaultRoutes []DefaultRoute
}

// DefaultRoute describes a unicast default route in the main routing table.
type DefaultRoute struct {
	IPv6    bool
	Link    int
	Gateway netip.Addr
}

// Interface reads the link, its addresses, and the namespace's default routes.
func (n NetNS) Interface(ctx context.Context, name string) (NetworkInterface, error) {
	var result NetworkInterface
	err := n.run(func() error {
		link, err := net.InterfaceByName(name)
		if err != nil {
			return fmt.Errorf("InterfaceByName(%s): %w", name, err)
		}
		result.Index, result.Flags = link.Index, link.Flags
		addresses, err := link.Addrs()
		if err != nil {
			return fmt.Errorf("Addrs(%s): %w", name, err)
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err != nil {
				return fmt.Errorf("ParsePrefix(%s): %w", address, err)
			}
			result.Addresses = append(result.Addresses, prefix)
		}
		result.DefaultRoutes, err = defaultRoutes(ctx)
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return NetworkInterface{}, err
	}
	return result, nil
}

// defaultRoutes reads the kernel's unicast default routes in the main routing table.
func defaultRoutes(ctx context.Context) ([]DefaultRoute, error) {
	conn, err := netlink.Dial(unix.NETLINK_ROUTE, &netlink.Config{})
	if err != nil {
		return nil, fmt.Errorf("Dial(NETLINK_ROUTE): %w", err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, fmt.Errorf("SetDeadline(default route lookup): %w", err)
		}
	}
	messages, err := conn.Execute(netlink.Message{
		Header: netlink.Header{Type: unix.RTM_GETROUTE, Flags: netlink.Request | netlink.Dump},
		Data:   make([]byte, unix.SizeofRtMsg),
	})
	if err != nil {
		return nil, fmt.Errorf("Execute(RTM_GETROUTE): %w", err)
	}
	var routes []DefaultRoute
	for _, message := range messages {
		var header unix.RtMsg
		offset, err := binary.Decode(message.Data, binary.NativeEndian, &header)
		if err != nil {
			return nil, fmt.Errorf("Decode(RtMsg): %w", err)
		}
		if header.Dst_len != 0 || header.Type != unix.RTN_UNICAST ||
			(header.Family != unix.AF_INET && header.Family != unix.AF_INET6) {
			continue
		}
		attrs, err := netlink.NewAttributeDecoder(message.Data[offset:])
		if err != nil {
			return nil, fmt.Errorf("NewAttributeDecoder(default route): %w", err)
		}
		route := DefaultRoute{IPv6: header.Family == unix.AF_INET6}
		table := uint32(header.Table)
		for attrs.Next() {
			switch attrs.Type() {
			case unix.RTA_TABLE:
				table = attrs.Uint32()
			case unix.RTA_OIF:
				route.Link = int(attrs.Uint32())
			case unix.RTA_GATEWAY:
				gateway, ok := netip.AddrFromSlice(attrs.Bytes())
				if !ok {
					return nil, fmt.Errorf("invalid gateway address in default route for family %d", header.Family)
				}
				route.Gateway = gateway
			}
		}
		if err := attrs.Err(); err != nil {
			return nil, fmt.Errorf("decode default route: %w", err)
		}
		if table == unix.RT_TABLE_MAIN {
			routes = append(routes, route)
		}
	}
	return routes, nil
}
