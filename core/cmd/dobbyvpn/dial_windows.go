//go:build windows

package main

import (
	"context"
	"errors"
	"net"
	"os"

	"core/clientserver/controljson"
	"core/clientserver/controlplane"

	"golang.org/x/sys/windows"
)

func dialService() controljson.Client {
	return withUnavailableDial(controljson.Client{Dial: dialWindowsControl})
}

func dialWindowsControl(ctx context.Context) (net.Conn, error) {
	conn, err := controlplane.DialDesktopControl(ctx)
	if err != nil {
		return nil, mapWindowsControlError(err)
	}
	return conn, nil
}

func mapWindowsControlError(err error) error {
	if err == nil {
		return nil
	}
	var verificationErr *controlplane.DesktopControlVerificationError
	if errors.As(err, &verificationErr) {
		return err
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && errors.Is(pathErr.Err, windows.ERROR_ACCESS_DENIED) {
		return &controljson.CallError{
			Code:    controljson.PermissionDeniedCode,
			Message: "Run dobby-cli as the user Dobby VPN was installed for, without another account.",
		}
	}
	return err
}
