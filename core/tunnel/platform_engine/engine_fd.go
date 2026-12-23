//go:build linux || android || ios

package platform_engine

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"

	"core/log"

	stackAdapter "github.com/xjasonlyu/tun2socks/v2/core/adapter"
	"github.com/xjasonlyu/tun2socks/v2/core/device"
	"github.com/xjasonlyu/tun2socks/v2/core/device/fdbased"
	"github.com/xjasonlyu/tun2socks/v2/core/device/iobased"
	"golang.org/x/sys/unix"
)

func startPlatformEngine(cfg EngineConfig, handler stackAdapter.TransportHandler) (bool, error) {
	offset := 0
	if runtime.GOOS == "ios" {
		offset = 4
	}
	return startStack(handler, func() (device.Device, error) {
		return openOwnedFileDevice(cfg.FD, TunnelMTU, offset)
	})
}

// ownedFileDevice keeps the *os.File used as the FD tunnel reader so teardown
// can close that file rather than only its integer descriptor. The file is
// registered with the runtime poller so Close wakes a blocked reader and
// lets teardown join the link endpoint before closing the stack.
type ownedFileDevice struct {
	*iobased.Endpoint
	file *os.File
	name string
	once sync.Once
}

func openOwnedFileDevice(fd int, mtu uint32, offset int) (device.Device, error) {
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("set packet-flow descriptor nonblocking: %w", err)
	}
	name := strconv.Itoa(fd)
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		return nil, fmt.Errorf("open packet-flow descriptor %d", fd)
	}
	dev := &ownedFileDevice{file: file, name: name}
	endpoint, err := iobased.New(newHeaderStrippedRW(file, mtu, offset), mtu, offset)
	if err != nil {
		return dev, fmt.Errorf("create packet endpoint: %w", err)
	}
	dev.Endpoint = endpoint
	return dev, nil
}

func (d *ownedFileDevice) Name() string { return d.name }
func (d *ownedFileDevice) Type() string { return fdbased.Driver }

// Wait joins the link endpoint's packet loops after Close. A partial device
// has no endpoint to wait for.
func (d *ownedFileDevice) Wait() {
	if d.Endpoint != nil {
		d.Endpoint.Wait()
	}
}

// Close runs in the device-close phase, before link-wait. Closing the os.File
// goes through internal/poll.FD.Close, which deregisters the descriptor from
// the runtime poller and wakes the blocked reader; closing the integer fd
// alone does not. The endpoint close then stops the outbound queue goroutine.
func (d *ownedFileDevice) Close() {
	d.once.Do(func() {
		if err := d.file.Close(); err != nil {
			log.Warnf(Category, "[Engine][FD] close packet-flow file: %v", err)
		}
		if d.Endpoint != nil {
			d.Endpoint.Close()
		}
	})
}

func stopPlatformEngine(ctx context.Context, stopDevice func(context.Context) error) error {
	// Close the owned file to interrupt the endpoint reader, then join link
	// callbacks outside stack locks. Stack.Wait must not run while an ingress
	// callback needs the stack's route mutex. Retain ownership on timeout so
	// the memoized phases can be awaited by the next Stop.
	if ownedDevice != nil {
		if err := stopPhaseCtx(ctx, "device-close", ownedDevice.Close); err != nil {
			return err
		}
		if waiter, ok := ownedDevice.(interface{ Wait() }); ok {
			if err := stopPhaseCtx(ctx, "link-wait", waiter.Wait); err != nil {
				return err
			}
		}
	}
	return stopDevice(ctx)
}
func platformInterfaceName() string { return "" }
