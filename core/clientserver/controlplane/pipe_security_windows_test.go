//go:build windows

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// Exercise the real transport without changing the installed service or its
// fixed pipe name. This process cannot be the SCM backend service process.
func TestDesktopControlRejectsFixtureServerBeforeRequest(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\DobbyVPN.Control.Test.%d`, os.Getpid())
	listener, err := winio.ListenPipe(name, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			received <- acceptErr
			return
		}
		defer conn.Close()
		if deadlineErr := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); deadlineErr != nil {
			received <- deadlineErr
			return
		}
		var data [1]byte
		var timeout net.Error
		n, readErr := conn.Read(data[:])
		if n != 0 {
			received <- fmt.Errorf("fixture received unauthenticated request bytes")
		} else if readErr == nil {
			received <- fmt.Errorf("fixture was not disconnected")
		} else if errors.As(readErr, &timeout) && timeout.Timeout() {
			received <- readErr
		} else {
			received <- nil
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialDesktopControlPipe(ctx, name)
	if conn != nil {
		conn.Close()
		t.Fatal("fixture server was authenticated")
	}
	if err == nil {
		t.Fatal("fixture server was accepted")
	}
	select {
	case err := <-received:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("fixture did not observe the rejected connection closing")
	}
}

func TestDesktopControlAccessMaskMatchesWindowsRights(t *testing.T) {
	want := uint32(windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE) &^ uint32(windows.FILE_APPEND_DATA)
	if desktopControlClientAccess != want {
		t.Fatalf("client mask=%#x, want=%#x", desktopControlClientAccess, want)
	}
	if desktopControlProcessQueryAccess != windows.PROCESS_QUERY_LIMITED_INFORMATION || desktopControlTokenQueryAccess != windows.TOKEN_QUERY {
		t.Fatal("identity query grants do not match Windows query rights")
	}
}

func TestDesktopControlProcessRequiresLocalSystemToken(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	release, err := openDesktopControlSystemProcess(uint32(os.Getpid()))
	if user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		if err != nil {
			t.Fatal(err)
		}
		release()
	} else {
		if err == nil {
			release()
			t.Fatal("accepted an ordinary process token as LocalSystem")
		}
	}
}

func TestDesktopControlIdentityQueryDescriptor(t *testing.T) {
	const installedUserSID = "S-1-5-21-100-200-300-1001"
	sid, err := windows.StringToSid(installedUserSID)
	if err != nil {
		t.Fatal(err)
	}
	for _, access := range []uint32{desktopControlProcessQueryAccess, desktopControlTokenQueryAccess} {
		original, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)")
		if err != nil {
			t.Fatal(err)
		}
		merged, err := desktopControlIdentityQueryDescriptor(original, sid, access)
		if err != nil {
			t.Fatal(err)
		}
		// Decode the actual merged ACL: System must retain full control and
		// the installed user must receive exactly one query-only grant.
		acl, _, err := merged.DACL()
		if err != nil {
			t.Fatal(err)
		}
		foundUser, foundSystem := false, false
		for i := uint32(0); i < 2; i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(acl, i, &ace); err != nil {
				t.Fatal(err)
			}
			aceSID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if aceSID.Equals(sid) {
				foundUser = true
				if uint32(ace.Mask) != access {
					t.Fatalf("installed user received excessive identity rights: %#x", ace.Mask)
				}
			} else if aceSID.IsWellKnown(windows.WinLocalSystemSid) {
				foundSystem = true
				if ace.Mask != windows.GENERIC_ALL {
					t.Fatal("existing System grant was changed")
				}
			} else {
				t.Fatal("unexpected identity query trustee")
			}
		}
		if !foundUser || !foundSystem || strings.Count(merged.String(), "(A;") != 2 {
			t.Fatalf("unexpected merged identity descriptor: %s", merged.String())
		}
	}
	for _, access := range []uint32{windows.GENERIC_ALL, windows.TOKEN_DUPLICATE, windows.WRITE_DAC} {
		original, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := desktopControlIdentityQueryDescriptor(original, sid, access); err == nil {
			t.Fatalf("allowed a non-query identity grant: %#x", access)
		}
	}
}
