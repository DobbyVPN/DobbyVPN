//go:build !(windows || android || ios)

package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"core/clientserver/controljson"
	"core/clientserver/controlplane"
	"core/sessionapi"

	"core/log"

	"github.com/sirupsen/logrus"
)

func explicitLogRoot() (string, error) {
	root := strings.TrimSpace(os.Getenv("DOBBY_LOG_ROOT"))
	if root == "" {
		root = os.TempDir()
	}
	return filepath.Abs(root)
}

func prepareLocalLogPath() (string, error) {
	root, path, err := explicitLocalLogPaths()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(os.Getenv("DOBBY_LOG_PRECREATED")) == "1" {
		err = validateManagedLocalLog(root, path)
	} else {
		err = prepareUnmanagedLocalLog(root, path)
	}
	return path, err
}

func explicitLocalLogPaths() (logRoot, logPath string, resultErr error) {
	requested := strings.TrimSpace(os.Getenv("DOBBY_LOG_PATH"))
	root := strings.TrimSpace(os.Getenv("DOBBY_LOG_ROOT"))
	if requested == "" {
		root, requested = defaultDesktopLogPath()
	} else if root == "" {
		var rootErr error
		root, rootErr = explicitLogRoot()
		if rootErr != nil {
			return "", "", rootErr
		}
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	path, err := filepath.Abs(requested)
	if err != nil {
		return "", "", err
	}
	if err := requireLocalLogPath(root, path, "explicit log path is outside the local temporary directory"); err != nil {
		return "", "", err
	}
	return root, path, nil
}

func requireLocalLogPath(root, path, message string) error {
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return errors.New(message)
	}
	return nil
}

func validateManagedLocalLog(root, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("managed explicit log target is unavailable: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("managed explicit log target must be a regular file")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	return requireLocalLogPath(resolvedRoot, resolvedParent, "managed explicit log path traverses outside its root")
}

func prepareUnmanagedLocalLog(root, path string) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		return err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	if err := requireLocalLogPath(resolvedRoot, resolvedParent, "explicit log path traverses outside the local temporary directory"); err != nil {
		return err
	}
	info, statErr := os.Lstat(path)
	switch {
	case statErr == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("explicit log target must be a regular file")
		}
	case !os.IsNotExist(statErr):
		return statErr
	}
	return nil
}

func defaultDesktopLogPath() (root, path string) {
	root = "/var/log/dobbyvpn"
	if runtime.GOOS == darwinPlatform {
		root = "/Library/Logs/DobbyVPN"
	}
	return root, filepath.Join(root, "backend.jsonl")
}

func run() {
	if err := initExplicitLocalLog(); err != nil {
		panic(fmt.Sprintf("failed to initialize local logging: %v", err))
	}
	defer func() { _ = log.Flush() }()
	// Convert logrus.Fatal (os.Exit) into a panic so goroutines can recover from it
	// instead of crashing the entire desktop control process.
	logrus.StandardLogger().ExitFunc = func(code int) {
		panic(fmt.Sprintf("fatal error (exit code %d)", code))
	}
	controlPath, pathErr := controlplane.ControlSocketPath()
	if pathErr != nil {
		panic(fmt.Sprintf("failed to listen for desktop control: %v", pathErr))
	}
	listener, err := controlplane.ListenControlSocket()
	if err != nil {
		panic(fmt.Sprintf("failed to listen for desktop control: %v", err))
	}
	// A failed recovery must not stop the service: the control socket opens,
	// clients see the error, and every Connect retries the recovery.
	startupFailure = prepareServiceProtection()
	if startupFailure == nil {
		startupFailure = recoverInterruptedState()
	}
	startRestore := prepareDesktopRestore(desktopProcessBinding(), releaseUnadoptedKillSwitch)
	serveDone := make(chan error, 1)
	go func() {
		handler := controljson.Handler{Binding: desktopProcessBinding(), StreamLogs: captureServiceLogs}
		if runtime.GOOS == "darwin" {
			handler.SubscriptionPeerConnected = controlplane.UnixControlPeerConnected
			handler.SubscriptionPeerCanHalfClose = true
		}
		serveDone <- controljson.Serve(listener, handler, controlplane.AuthenticateLocalPeer)
	}()
	log.Debugf(desktopLogCategory, "desktop JSON control socket ready at %s", controlPath)
	startRestore()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go watchNetworkChanges(newNetworkEvents())
	var serveErr error
	select {
	case <-signals:
	case serveErr = <-serveDone:
	}
	// Keep the signal handler installed while cleanup runs, so a second signal
	// cannot kill the process mid-cleanup. It is released explicitly because the
	// failure path below exits without running deferred calls.
	shutdownErr := shutdownDesktop(listener.Close, serveErr, desktopProcessBinding())
	signal.Stop(signals)
	if shutdownErr != nil {
		exitWithShutdownError(shutdownErr)
	}
}

func (c *Executor) Execute(mode string) {
	switch mode {
	case "release-legacy-protection":
		if err := releaseLegacyInstallationGuard(context.Background()); err != nil {
			exitWithShutdownError(err)
		}
	case "release-protection":
		clearState := sessionapi.FileSourceStore.RemoveInstallation
		if runtime.GOOS == "linux" {
			clearState = sessionapi.FileSourceStore.ClearActivation
		}
		if err := releaseDesktopInstallationProtection(
			context.Background(),
			connectionSourceStore,
			clearState,
		); err != nil {
			exitWithShutdownError(err)
		}
	case "normal":
		run()
	default:
		log.Errorf(desktopLogCategory, "Invalid run mode")
	}
}

// Keep the ordinary failure path callable by subprocess regressions: os.Exit
// must preserve the cleanup error and nonzero status without a panic trace.
func exitWithShutdownError(err error) {
	log.Errorf(desktopLogCategory, "desktop shutdown failed: %v", err)
	fmt.Fprintf(os.Stderr, "desktop shutdown failed: %v\n", err)
	os.Exit(1)
}
