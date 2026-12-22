package protected_dialer

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"

	"core/dnscache"
	"core/log"
)

// DestinationPermissions is the platform filter owned by one VPN network.
// An attempt may authorize actual transport destinations and retires those
// permissions only after its protocol and application flows have closed.
type DestinationPermissions interface {
	Authorize(context.Context, uint64, string, string) error
	Retire(context.Context, uint64) error
}

var destinationOwner struct {
	sync.Mutex
	permissions DestinationPermissions
}

func SetDestinationPermissions(owner DestinationPermissions) {
	destinationOwner.Lock()
	destinationOwner.permissions = owner
	destinationOwner.Unlock()
}

type scopeKey struct{}

type serverEndpointKey struct{}

// WithServerEndpoint marks a dial to the VPN server endpoint of the current
// profile. Only such a dial may use the server's remembered address when the
// physical network's DNS fails (dnscache.ResolveServerAddresses).
func WithServerEndpoint(ctx context.Context) context.Context {
	return context.WithValue(ctx, serverEndpointKey{}, true)
}

func isServerEndpoint(ctx context.Context) bool {
	server, _ := ctx.Value(serverEndpointKey{}).(bool)
	return server
}

type SocketScope struct {
	// gate serializes admission, Authorize and Retire. Active platform calls
	// finish synchronously inside the caller's descriptor lifetime.
	gate        chan struct{}
	active      sync.WaitGroup
	ctx         context.Context
	cancel      context.CancelFunc
	generation  uint64
	protect     func(context.Context, int) error
	permissions DestinationPermissions
	closed      bool
}

func NewSocketScope(parent context.Context, generation uint64, protect func(context.Context, int) error) (context.Context, *SocketScope) {
	ctx, cancel := context.WithCancel(parent)
	destinationOwner.Lock()
	permissions := destinationOwner.permissions
	destinationOwner.Unlock()
	scope := &SocketScope{
		gate: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
		generation: generation, protect: protect, permissions: permissions,
	}
	return context.WithValue(ctx, scopeKey{}, scope), scope
}

func (s *SocketScope) Close(ctx context.Context) error {
	// Wake queued dials even if another authorization is still running.
	s.cancel()
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	if s.closed {
		return nil
	}
	// Add and Wait are ordered by gate. A failed Retire leaves admission
	// canceled but lets a later Close retry the same generation.
	s.active.Wait()
	if s.permissions != nil {
		if err := s.permissions.Retire(ctx, s.generation); err != nil {
			return err
		}
	}
	s.closed = true
	return nil
}

func withSocketScope(ctx, owner context.Context) context.Context {
	if owner == nil {
		return ctx
	}
	ctx = dnscache.InheritEndpointIdentity(ctx, owner)
	if scope, ok := owner.Value(scopeKey{}).(*SocketScope); ok {
		return context.WithValue(ctx, scopeKey{}, scope)
	}
	return ctx
}

func (s *SocketScope) protectFD(ctx context.Context, fd uintptr, network, address string) error {
	return s.protectDestinations(ctx, fd, network, []string{address})
}

func (s *SocketScope) protectDestinations(ctx context.Context, fd uintptr, network string, addresses []string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.ctx.Err()
	case s.gate <- struct{}{}:
	}
	parallel := false
	defer func() {
		if parallel {
			s.active.Done()
		} else {
			<-s.gate
		}
	}()
	if s.closed {
		return errors.New("socket attempt is retired")
	}
	var peers []string
	for _, address := range addresses {
		if isLoopback(address) {
			continue
		}
		// Cancellation can race with admission or any permission in a batch.
		if err := errors.Join(ctx.Err(), s.ctx.Err()); err != nil {
			return err
		}
		if s.permissions != nil {
			if err := s.permissions.Authorize(ctx, s.generation, network, address); err != nil {
				return err
			}
		}
		peers = append(peers, address)
	}
	if err := errors.Join(ctx.Err(), s.ctx.Err()); err != nil || len(peers) == 0 {
		return err
	}
	if s.protect != nil {
		if fd > uintptr(^uint(0)>>1) {
			return errors.New("socket descriptor overflows int")
		}
		return s.protect(ctx, int(fd))
	}
	if s.permissions != nil {
		// Windows selects and validates an underlay per socket. Do not
		// queue other dials behind this lookup or detach work from Control.
		s.active.Add(1)
		parallel = true
		<-s.gate
	}
	if err := protectPlatformDestinations(fd, network, peers); err != nil {
		return err
	}
	return errors.Join(ctx.Err(), s.ctx.Err())
}

func protectPlatformDestinations(fd uintptr, network string, addresses []string) error {
	peers := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if !isLoopback(address) {
			peers = append(peers, address)
		}
	}
	addresses = peers
	if len(addresses) == 0 {
		return nil
	}
	if protector == nil {
		return ErrSocketProtectionUnavailable
	}
	if batch, ok := protector.(batchPlatformProtector); ok {
		if err := batch.ProtectDestinations(fd, network, addresses); err != nil {
			return fmt.Errorf("%w: network=%s destinations=%v: %w", ErrSocketProtectionUnavailable, network, addresses, err)
		}
		return nil
	}
	return protectPlatformFD(fd, network, addresses[0])
}

func protectContextDestinations(ctx context.Context, fd uintptr, network string, addresses []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if scope, ok := ctx.Value(scopeKey{}).(*SocketScope); ok {
		return scope.protectDestinations(ctx, fd, network, addresses)
	}
	return protectPlatformDestinations(fd, network, addresses)
}

func ProtectRawConnContext(ctx context.Context, network, address string, connection interface{ Control(func(uintptr)) error }) error {
	var protectionErr error
	if err := connection.Control(func(fd uintptr) { protectionErr = protectContextFD(ctx, fd, network, address) }); err != nil {
		return err
	}
	return protectionErr
}

func protectContextFD(ctx context.Context, fd uintptr, network, address string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if scope, ok := ctx.Value(scopeKey{}).(*SocketScope); ok {
		return scope.protectFD(ctx, fd, network, address)
	}
	return protectPlatformFD(fd, network, address)
}

// Native libraries that expose only the descriptor supply their retained,
// numeric upstream inventory. No global "current attempt" callback is used.
func ProtectSocketDestinations(ctx context.Context, fd int, addresses []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fd < 0 {
		log.Errorf(Category, "[Protect] external socket inspection failed fd=%d: invalid descriptor", fd)
		return fmt.Errorf("%w: invalid socket descriptor %d", ErrSocketProtectionUnavailable, fd)
	}
	network, err := socketNetworkFromDescriptor(fd)
	if err != nil {
		log.Errorf(Category, "[Protect] external socket inspection failed fd=%d err=%v", fd, err)
		return fmt.Errorf("%w: inspect external socket fd=%d: %w", ErrSocketProtectionUnavailable, fd, err)
	}
	if len(addresses) == 0 {
		return errors.New("native socket has no authorized destinations")
	}
	// Native engines may resolve both families before creating individual
	// sockets. Authorize only peers that this descriptor can reach; passing
	// the entire mixed list to a per-family guard rejects a valid socket.
	var matching []string
	ipv4 := network == networkTCP4 || network == networkUDP4
	for _, address := range addresses {
		ip, parseErr := netip.ParseAddr(address)
		if parseErr != nil {
			peer, portErr := netip.ParseAddrPort(address)
			if portErr != nil {
				return fmt.Errorf("native socket destination is not numeric: %q: %w", address, portErr)
			}
			ip = peer.Addr()
		}
		if ip.Unmap().Is4() == ipv4 {
			matching = append(matching, address)
		}
	}
	if len(matching) == 0 {
		return fmt.Errorf("native socket has no %s destination among %v", network, addresses)
	}
	if err := protectContextDestinations(ctx, uintptr(fd), network, matching); err != nil {
		log.Errorf(Category, "[Protect] external socket protection failed fd=%d network=%s destinations=%v err=%v", fd, network, matching, err)
		return err
	}
	return nil
}
