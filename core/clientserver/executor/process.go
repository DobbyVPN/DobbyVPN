//go:build !(android || ios)

package executor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"core/clientserver/controlplane"
	"core/sessionapi"
	"core/sessionapi/mobilebinding"
	"core/sessionapi/runtime"
)

// Closing the listener stops new transports. The manager also fences requests
// already accepted by a handler before it waits for the generation's cleanup.
func shutdownDesktop(closeControl func() error, serveErr error, owner *mobilebinding.Binding) error {
	_, closeErr := filterDesktopCloseError(closeControl())
	return errors.Join(serveErr, closeErr, owner.StopAndWait(context.Background()))
}

// Keep unchanged hard subtrees intact. Only routine terminal causes may be
// removed: matching a wrapper or join could discard an independent failure.
func filterDesktopCloseError(err error) (changed bool, remaining error) {
	if err == nil {
		return false, nil
	}
	switch node := err.(type) { //nolint:errorlint // Inspect this node, not a matching descendant.
	case interface{ Unwrap() []error }:
		children := node.Unwrap()
		var kept []error
		for i, child := range children {
			if child == nil {
				continue
			}
			childChanged, rest := filterDesktopCloseError(child)
			if childChanged && !changed {
				changed = true
				kept = make([]error, 0, len(children))
				for _, previous := range children[:i] {
					if previous != nil {
						kept = append(kept, previous)
					}
				}
			}
			if changed && rest != nil {
				kept = append(kept, rest)
			}
		}
		if !changed {
			return false, err
		}
		switch len(kept) {
		case 0:
			return true, nil
		case 1:
			return true, kept[0]
		default:
			return true, errors.Join(kept...)
		}
	case interface{ Unwrap() error }:
		if child := node.Unwrap(); child != nil {
			childChanged, rest := filterDesktopCloseError(child)
			if !childChanged {
				return false, err
			}
			if rest == nil {
				return true, nil
			}
			return true, &desktopCloseErrorContext{original: err, remaining: rest}
		}
	}
	if errors.Is(err, net.ErrClosed) {
		return true, nil
	}
	return false, err
}

// Retain diagnostic context without exposing the original, unfiltered causes.
type desktopCloseErrorContext struct {
	original  error
	remaining error
}

func (e *desktopCloseErrorContext) Error() string { return e.original.Error() }
func (e *desktopCloseErrorContext) Unwrap() error { return e.remaining }

var (
	processOnce    sync.Once
	processBinding *mobilebinding.Binding
	// startupFailure is set before the first desktopProcessBinding call by
	// platforms whose startup recovery failed without stopping the service.
	startupFailure        error
	startupCleanupPending bool
	retainedProtection    bool
	// connectionSourceStore is a seam for the startup-path test.
	connectionSourceStore = controlplane.ConnectionSourceStore
)

func releaseDesktopInstallationProtection(
	ctx context.Context,
	installationStore func() (sessionapi.SourceStore, error),
	clearState func(sessionapi.FileSourceStore, context.Context) error,
) error {
	var policyErr error
	if desktopProtection != nil {
		policyErr = desktopProtection.SetEnabled(ctx, false)
	}
	store, err := installationStore()
	if err != nil {
		return errors.Join(policyErr, err)
	}
	file, ok := store.(sessionapi.FileSourceStore)
	if !ok {
		return errors.Join(policyErr, errors.New("installed configuration storage unavailable"))
	}
	return errors.Join(policyErr, clearState(file, ctx))
}

func prepareServiceProtection() error {
	if desktopProtection == nil {
		return nil
	}
	var err error
	retainedProtection, err = desktopProtection.Recover(context.Background())
	return err
}

func desktopProcessBinding() *mobilebinding.Binding {
	processOnce.Do(func() {
		sourceStore, err := connectionSourceStore()
		if err != nil {
			panic(fmt.Sprintf("failed to locate desktop connection URL storage: %v", err))
		}
		manager := sessionapi.NewManager(sessionapi.ManagerOptions{
			Runtime:               desktopRuntime(),
			SourceStore:           sourceStore,
			RestoreLoader:         runtime.ProtectedRestoreLoader(),
			StartupFailure:        startupFailure,
			StartupCleanupPending: startupCleanupPending,
			Protection:            desktopProtection, RetainedProtection: retainedProtection,
		})
		processBinding = mobilebinding.NewForDesktop(manager)
	})
	return processBinding
}
