//go:build windows && !(android || ios)

package internal

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"core/dnscache"
	"core/iprange"
	"core/log"
	"core/routing"
	"core/tunnel"
	"core/tunnel/platform_engine"
	"core/tunnel/protected_dialer"
)

var windowsRunSequence atomic.Uint64

func (app *App) Run(ctx context.Context, initResult chan<- error) (runErr error) {
	defer func() { runErr = app.finishCleanup(ctx, runErr) }()
	startedAt := time.Now()
	plan := routing.NewPlan(fmt.Sprintf("windows-%d-%d", startedAt.UnixNano(), windowsRunSequence.Add(1)))
	if app.RoutingConfig == nil {
		err := errors.New("routing config is not initialized")
		signalInit(initResult, err)
		return err
	}
	var ownedEngine *tunnel.Engine
	app.setCleanup(namedRelease{"plan-close", plan.Close}, namedRelease{"engine-stop", func(ctx context.Context) error {
		if ownedEngine != nil {
			return ownedEngine.Stop(ctx)
		}
		return nil
	}}, namedRelease{"route-reset", func(context.Context) error { protected_dialer.ResetDefaultRoute(); return nil }})

	// Capture before tunnel DNS is installed. Each later lookup captures the same
	// native physical interface source, never the VPN-overridden global resolver.
	ipv4, ipv6, err := routing.WindowsPhysicalInterfaces()
	if err != nil {
		signalInit(initResult, err)
		return err
	}
	resolverIndex := ipv4
	if resolverIndex == 0 {
		resolverIndex = ipv6
	}
	if _, _, _, err = dnscache.CaptureWindowsInterface(ctx, resolverIndex, ipv4 != 0, ipv6 != 0); err != nil {
		signalInit(initResult, err)
		return err
	}
	physical, err := net.InterfaceByIndex(resolverIndex)
	if err != nil {
		signalInit(initResult, err)
		return err
	}
	protected_dialer.SetPhysicalInterfaces(ipv4, ipv6)
	ownedEngine, err = tunnel.StartOwnedEngine(platform_engine.EngineConfig{FD: -1, UplinkIface: physical.Name})
	app.Engine = ownedEngine
	if err != nil {
		signalInit(initResult, err)
		return err
	}
	app.retainDesktopTunnelPolicy(platform_engine.WindowsTunnelPolicy())
	guard := platform_engine.WindowsNetworkProtection()
	if guard == nil {
		err = errors.New("Windows network protection owner missing")
		signalInit(initResult, err)
		return err
	}
	if excluded, ok := guard.(interface {
		SetExcluded(context.Context, *iprange.Set, *iprange.Set) error
	}); ok {
		app.Guard = excluded
	}

	var preferred4, preferred6 atomic.Uint64
	if ipv4 != 0 {
		if identity, e := routing.WindowsUnderlayIdentity(uint32(ipv4)); e == nil {
			preferred4.Store(identity.LUID)
		}
	}
	if ipv6 != 0 {
		if identity, e := routing.WindowsUnderlayIdentity(uint32(ipv6)); e == nil {
			preferred6.Store(identity.LUID)
		}
	}
	capture := func(queryCtx context.Context) (string, dnscache.Resolver, error) {
		v4, v6, err := routing.WindowsPhysicalInterfacesPreferred(preferred4.Load(), preferred6.Load())
		if err != nil {
			protected_dialer.ResetDefaultRoute()
			return "", nil, errors.Join(err, guard.UpdateBootstrap(queryCtx, "unavailable", nil))
		}
		var luid4, luid6 uint64
		if v4 != 0 {
			identity, e := routing.WindowsUnderlayIdentity(uint32(v4))
			if e != nil {
				return "", nil, e
			}
			luid4 = identity.LUID
		}
		if v6 != 0 {
			identity, e := routing.WindowsUnderlayIdentity(uint32(v6))
			if e != nil {
				return "", nil, e
			}
			luid6 = identity.LUID
		}
		preferred4.Store(luid4)
		preferred6.Store(luid6)
		protected_dialer.SetPhysicalInterfaces(v4, v6)
		index := v4
		if index == 0 {
			index = v6
		}
		identity, servers, resolve, err := dnscache.CaptureWindowsInterface(queryCtx, index, v4 != 0, v6 != 0)
		if err != nil {
			return "", nil, errors.Join(err, guard.UpdateBootstrap(queryCtx, "unavailable", nil))
		}
		identity = fmt.Sprintf("%s:families=%d,%d", identity, v4, v6)
		if err = guard.UpdateBootstrap(queryCtx, identity, servers); err != nil {
			return "", nil, err
		}
		// Also fence the physical default selection: a DNS answer from an old link
		// must not be used after Windows has switched the preferred uplink.
		fenced := func(lookupCtx context.Context, host string) ([]net.IPAddr, error) {
			addresses, err := resolve(lookupCtx, host)
			after4, after6, inspectErr := routing.WindowsPhysicalInterfacesPreferred(luid4, luid6)
			if inspectErr != nil {
				return nil, errors.Join(err, inspectErr)
			}
			if after4 != v4 || after6 != v6 {
				return nil, errors.Join(err, errors.New("physical Windows network changed during DNS lookup"))
			}
			for _, pair := range []struct {
				index int
				luid  uint64
			}{{after4, luid4}, {after6, luid6}} {
				if pair.index == 0 {
					continue
				}
				identity, identityErr := routing.WindowsUnderlayIdentity(uint32(pair.index))
				if identityErr != nil {
					return nil, errors.Join(err, identityErr)
				}
				if identity.LUID != pair.luid {
					return nil, errors.Join(err, errors.New("physical Windows interface identity changed during DNS lookup"))
				}
			}
			return addresses, err
		}
		return identity, fenced, nil
	}
	app.DNSCache.SetResolverSource(capture)
	if _, _, err = capture(ctx); err != nil {
		signalInit(initResult, err)
		return err
	}
	ownedRoutes, err := routing.ConfigureTrackedWindowsRouting(plan, ownedEngine.InterfaceName())
	if err != nil {
		signalInit(initResult, err)
		return err
	}
	priority, err := platform_engine.WatchWindowsPriority(plan, ownedEngine.InterfaceName(), ownedRoutes)
	if err != nil {
		signalInit(initResult, err)
		return err
	}
	readyFields := retainedNetworkReadyFields(app.NetworkRef, ownedEngine.InterfaceName())
	readyFields["ipv4_interface"] = ipv4
	readyFields["ipv6_interface"] = ipv6
	readyFields["duration_ms"] = time.Since(startedAt).Milliseconds()
	log.Info(Category, "Windows retained network ready", readyFields)
	signalInit(initResult, nil)

	// Keep socket bindings and bootstrap permissions current even while no
	// protocol is working. Lookups refresh synchronously as well. This cadence
	// observes native changes; it is not a readiness or shutdown deadline.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	previousError := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-priority.Events():
			if ctx.Err() == nil {
				if err := priority.Refresh(); err != nil {
					return err
				}
			}
		case <-ticker.C:
			if err := priority.Refresh(); err != nil {
				return err
			}
			refreshCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, _, err := capture(refreshCtx)
			cancel()
			if err != nil {
				if err.Error() != previousError {
					log.Error(Category, "Windows physical network refresh failed", map[string]any{"cause": err.Error()})
					previousError = err.Error()
				}
			} else if previousError != "" {
				log.Info(Category, "Windows physical network available", nil)
				previousError = ""
			}
		}
	}
}
