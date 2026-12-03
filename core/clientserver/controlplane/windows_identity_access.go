//go:build windows

package controlplane

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/windows"
)

// Prepare authentication before publishing the endpoint. A standard installed
// user must be able to query the LocalSystem service identity without elevation.
// Preserve the existing process/token DACLs and add only the two query rights.
func allowDesktopControlIdentityQueries(userSID *windows.SID) error {
	process := windows.CurrentProcess()
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY|windows.READ_CONTROL|windows.WRITE_DAC, &token); err != nil {
		return fmt.Errorf("open service token security: %w", err)
	}
	defer func() { _ = token.Close() }()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	if !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return fmt.Errorf("desktop control server must run as LocalSystem")
	}
	if err := grantDesktopControlIdentityQuery(process, userSID, desktopControlProcessQueryAccess); err != nil {
		return fmt.Errorf("grant service process query: %w", err)
	}
	if err := grantDesktopControlIdentityQuery(windows.Handle(token), userSID, desktopControlTokenQueryAccess); err != nil {
		return fmt.Errorf("grant service token query: %w", err)
	}
	return nil
}

func grantDesktopControlIdentityQuery(handle windows.Handle, userSID *windows.SID, access uint32) error {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	merged, err := desktopControlIdentityQueryDescriptor(sd, userSID, access)
	if err != nil {
		return err
	}
	return windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION, merged)
}

func desktopControlIdentityQueryDescriptor(sd *windows.SECURITY_DESCRIPTOR, userSID *windows.SID, access uint32) (*windows.SECURITY_DESCRIPTOR, error) {
	if userSID == nil || (access != desktopControlProcessQueryAccess && access != desktopControlTokenQueryAccess) {
		return nil, fmt.Errorf("invalid desktop control identity query grant")
	}
	// An absent/null DACL is fully permissive; do not silently replace it with
	// an ACL containing only the client and lock the service out of its token.
	acl, _, err := sd.DACL()
	if err != nil {
		return nil, err
	}
	if acl == nil {
		return nil, fmt.Errorf("service identity object has no restrictive DACL")
	}
	var pinner runtime.Pinner
	pinner.Pin(userSID)
	defer pinner.Unpin()
	return windows.BuildSecurityDescriptor(nil, nil, []windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.ACCESS_MASK(access),
		AccessMode:        windows.GRANT_ACCESS,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(userSID),
		},
	}}, nil, sd)
}
