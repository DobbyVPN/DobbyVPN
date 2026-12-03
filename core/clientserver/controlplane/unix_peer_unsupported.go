//go:build !linux && !darwin && !(windows || android || ios)

package controlplane

import (
	"errors"
	"net"
	"os"
)

func peerCredentials(net.Conn) (int, int, error) { return 0, -1, errWrongLocalConnection }

var currentUID = os.Getuid

func privilegedDefaultPeerUID() (int, error) {
	return 0, errors.New("privileged peer discovery is unsupported on this platform")
}

func authorizePrivilegedPeer(uid int) error {
	expected, err := privilegedPeerUID()
	if err != nil {
		return err
	}
	if uid != expected {
		return &peerUIDMismatchError{peerUID: uid, expectedUID: expected}
	}
	return nil
}

func privilegedListenOwnerUID() (int, error) { return privilegedPeerUID() }

func privilegedSocketModes() (dirMode, socketMode os.FileMode) { return 0o711, 0o600 }
