//go:build ios

package dobbyvpn

import (
	"context"
	"encoding/json"

	"core/sessionapi"
	"core/sessionapi/mobilebinding"
	"core/tunnel"

	"golang.org/x/sys/unix"
)

const utunControlName = "com.apple.net.utun_control"
const logCategory = "ios_exports"

var mobileSessions = mobilebinding.New(nil)
var subscriptionRequests sessionapi.SubscriptionRequests

// PlatformCallbacks is declared in the bound package so gobind emits the
// Objective-C protocol instead of skipping an interface imported from another
// Go package.
type PlatformCallbacks interface {
	AcquireTunnel(sessionID string, generation int64, dnsServersJSON string) string
	ReleaseTunnel(sessionID string, generation int64, fd int32, timeoutMillis int64) string
	ProtectSocket(sessionID string, generation int64, fd int32) bool
	UnderlyingNetwork(sessionID string, generation int64) string
	PublishState(
		sessionID string,
		generation int64,
		state string,
		failureCode string,
	)
	LoadSourceURL() string
	SaveSourceURL(value string) bool
	ClearSourceURL() bool
	LoadAcceptedRecord() (string, error)
	SaveAcceptedRecord(string) error
	ClearAcceptedRecord() error
	LoadActivation() string
	SaveActivation(string) bool
}

// RegisterSessionPlatform installs the NetworkExtension boundary used by the
// shared runtime.
func RegisterSessionPlatform(callbacks PlatformCallbacks) string {
	if err := mobileSessions.Resume(); err != nil {
		return err.Error()
	}
	mobileSessions.SetPlatformCallbacks(callbacks)
	mobileSessions.AttachSourceStore()
	return ""
}

// CallSessionJSON accepts the same method/params command used by desktop
// control. iOS configuration bytes arrive separately from the NetworkExtension
// message through the request-scoped Keychain mailbox.
func CallSessionJSON(operationID, method string, params []byte, rawConfiguration []byte, hasConfiguration bool) string {
	return mobileSessions.CallJSONWithOperation(
		context.Background(), operationID, method, json.RawMessage(params), rawConfiguration, hasConfiguration,
	)
}

// CallSessionJSONOnSubscriptionPath fences a manual request to the provider's observed network.
func CallSessionJSONOnSubscriptionPath(operationID, method string, params []byte, rawConfiguration []byte, hasConfiguration bool, revision int64) string {
	ctx := sessionapi.WithSubscriptionPath(context.Background(), revision)
	return mobileSessions.CallJSONWithOperation(ctx, operationID, method, json.RawMessage(params), rawConfiguration, hasConfiguration)
}

// ReserveSubscriptionConfigure is used by the provider's existing preflight Snapshot.
func ReserveSubscriptionConfigure(requestID string) bool {
	return subscriptionRequests.Reserve(requestID)
}

func CancelSubscriptionConfigure(requestID string) {
	subscriptionRequests.Cancel(requestID)
}

// CallReservedSubscriptionConfigure admits only this request's reservation.
// Request identity is independent from the lifecycle diagnostic operation ID.
func CallReservedSubscriptionConfigure(requestID, operationID string, params, rawConfiguration []byte, revision int64) string {
	ctx, finished, ok := subscriptionRequests.Admit(context.Background(), requestID)
	if !ok {
		return `{"ok":false,"error":{"code":"CANCELED","message":"Subscription refresh was canceled or expired."}}`
	}
	defer finished()
	ctx = sessionapi.WithSubscriptionPath(ctx, revision)
	return mobileSessions.CallJSONWithOperation(ctx, operationID, "Configure", json.RawMessage(params), rawConfiguration, true)
}

func SubscriptionPathRevision() int64 { return mobileSessions.SubscriptionPathRevision() }

// SubscriptionPathChanged cancels a late manual subscription response.
func SubscriptionPathChanged() { mobileSessions.SubscriptionPathChanged() }

// ResourceDiagnostics reports process-local Go memory and tunnel flow counts.
func ResourceDiagnostics() string { return tunnel.ResourceDiagnostics() }

func SetFlowPressure(sessionID string, generation int64, level int) bool {
	return generation > 0 && level >= 0 && level <= int(tunnel.FlowPressureCritical) &&
		tunnel.SetFlowPressure(sessionID, uint64(generation), tunnel.FlowPressure(level))
}

func ActiveFlowGeneration() int64 {
	return int64(tunnel.ActiveFlowGeneration())
}

func CloseFlowsForPath(sessionID string, generation, attempt, revision int64) bool {
	return generation > 0 && attempt > 0 && revision > 0 &&
		tunnel.CloseFlowsForPath(sessionID, uint64(generation), uint64(attempt), uint64(revision))
}

func GetTunnelFileDescriptor() int {
	ctlInfo := &unix.CtlInfo{}
	copy(ctlInfo.Name[:], utunControlName)
	for fd := 0; fd < 1024; fd++ {
		addr, err := unix.Getpeername(fd)
		if err != nil {
			continue
		}
		addrCTL, ok := addr.(*unix.SockaddrCtl)
		if !ok {
			continue
		}
		if ctlInfo.Id == 0 && unix.IoctlCtlInfo(fd, ctlInfo) != nil {
			continue
		}
		if addrCTL.ID == ctlInfo.Id {
			return fd
		}
	}
	return -1
}

// StopSessionAndWait is the provider lifecycle boundary, separate from the
// public command protocol. Callbacks stay registered until release completes.
func StopSessionAndWait(operationID string) string {
	if err := mobileSessions.StopAndWaitWithOperation(context.Background(), operationID); err != nil {
		return err.Error()
	}
	mobileSessions.SetPlatformCallbacks(nil)
	return ""
}

// RestoreSession starts the saved Go selection for an OS/On Demand launch and
// returns after its network owner has acquired protection (or startup fails).
func RestoreSession() string { return mobileSessions.Restore(false) }

// ParseImportLink interprets activation in the containing app without starting its provider.
func ParseImportLink(value string) string { return mobilebinding.ParseImportLink(value) }

// InspectAcceptedConfiguration reads saved inventory without starting the provider.
func InspectAcceptedConfiguration(record string) string {
	return mobilebinding.InspectAcceptedConfiguration(record)
}
