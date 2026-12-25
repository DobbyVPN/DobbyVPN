//go:build windows

package controlplane

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/windows"
)

// allowDesktopControlIdentityQueries lets the installed standard user verify
// the LocalSystem service before exchanging control data. Only query rights
// are added; existing process and token DACL entries remain intact. Direct
// normal-mode backends run as the caller, who can already query its own
// process and token, so no DACL change is needed there.
func allowDesktopControlIdentityQueries(userSID *windows.SID) error {
	current, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if current == nil || current.User.Sid == nil {
		return fmt.Errorf("desktop control server token identity is unavailable")
	}
	if !current.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return nil
	}
	if userSID == nil || userSID.IsWellKnown(windows.WinLocalSystemSid) {
		return fmt.Errorf("desktop control installed user is unavailable")
	}

	process := windows.CurrentProcess()
	var processToken windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY|windows.READ_CONTROL|windows.WRITE_DAC, &processToken); err != nil {
		return fmt.Errorf("open service token security: %w", err)
	}
	defer func() { _ = processToken.Close() }()

	if err := grantDesktopControlIdentityQuery(process, userSID, desktopControlProcessQueryAccess); err != nil {
		return fmt.Errorf("grant service process query: %w", err)
	}
	if err := grantDesktopControlIdentityQuery(windows.Handle(processToken), userSID, desktopControlTokenQueryAccess); err != nil {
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
	if sd == nil || userSID == nil || (access != desktopControlProcessQueryAccess && access != desktopControlTokenQueryAccess) {
		return nil, fmt.Errorf("invalid desktop control identity query grant")
	}
	// An absent/null DACL is fully permissive; replacing it with a query-only
	// DACL would remove the service's own access to its process or token.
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
