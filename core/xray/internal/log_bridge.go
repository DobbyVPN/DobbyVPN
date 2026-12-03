package internal

import (
	"fmt"
	"sync"
	"sync/atomic"

	coreCommon "core/common"
	appLog "core/log"
	"core/xray/common"

	xrayAppLog "github.com/xtls/xray-core/app/log"
	xrayLog "github.com/xtls/xray-core/common/log"
)

// xrayStreamNoticeLimit bounds how many promoted stream endings one Xray start
// reports before they drop to debug, so a cancellation storm cannot flood the
// retained log. Genuine Xray warnings and errors are not counted.
const xrayStreamNoticeLimit = 20

var (
	xrayLogBridgeMu      sync.Mutex
	registeredXrayBridge *xrayLogBridge
	xrayLogCreatorSet    bool
)

// SetupXrayLogging initializes the log redirection for xray-core.
func SetupXrayLogging(logLevel xrayLog.Severity) {
	xrayLogBridgeMu.Lock()
	defer xrayLogBridgeMu.Unlock()

	if registeredXrayBridge != nil {
		registeredXrayBridge.streamNotice.Store(coreCommon.NewNoticeBudget(xrayStreamNoticeLimit))
		registeredXrayBridge.logLevel.Store(int32(logLevel))
		appLog.Infof(common.Category, "Updated xray logging level=%s", XrayLogLevelName(logLevel))
		return
	}

	appLog.Infof(common.Category, "Start xray's logging setup level=%s", XrayLogLevelName(logLevel))
	registeredXrayBridge = &xrayLogBridge{}
	registeredXrayBridge.streamNotice.Store(coreCommon.NewNoticeBudget(xrayStreamNoticeLimit))
	registeredXrayBridge.logLevel.Store(int32(logLevel))
	xrayLog.RegisterHandler(registeredXrayBridge)
	registerXrayConsoleLogCreatorLocked()
	appLog.Infof(common.Category, "End xray's logging setup")
}

func registerXrayConsoleLogCreatorLocked() {
	if xrayLogCreatorSet {
		return
	}
	if err := xrayAppLog.RegisterHandlerCreator(xrayAppLog.LogType_Console, func(xrayAppLog.LogType, xrayAppLog.HandlerCreatorOptions) (xrayLog.Handler, error) {
		return registeredXrayBridge, nil
	}); err != nil {
		appLog.Warnf(common.Category, "failed to register xray console log bridge: %v", err)
		return
	}
	xrayLogCreatorSet = true
	appLog.Infof(common.Category, "Registered xray console log bridge")
}

type xrayLogBridge struct {
	logLevel     atomic.Int32
	streamNotice atomic.Pointer[coreCommon.NoticeBudget]
}

// takePromotedStreamEnd charges one info stream ending raised to warning to
// this Xray start's budget and reports whether it may still be logged as a
// warning.
func (l *xrayLogBridge) takePromotedStreamEnd() bool {
	budget := l.streamNotice.Load()
	if budget == nil {
		// Directly constructed bridges also get a concurrency-safe budget.
		l.streamNotice.CompareAndSwap(nil, coreCommon.NewNoticeBudget(xrayStreamNoticeLimit))
		budget = l.streamNotice.Load()
	}
	ok, exhaustedNow := budget.Take()
	if exhaustedNow {
		appLog.Warnf("Xray-Core", "stream ending diagnostics suppressed after %d records", xrayStreamNoticeLimit)
	}
	return ok
}

func (l *xrayLogBridge) Handle(msg xrayLog.Message) {
	switch msg := msg.(type) {
	case *xrayLog.AccessMessage:
		appLog.Debugf("Xray-Core", "%s", msg.String())
	case *xrayLog.DNSLog:
		appLog.Debugf("Xray-Core", "%s", msg.String())
	case *xrayLog.GeneralMessage:
		text := fmt.Sprint(msg.Content)
		severity := classifyXrayMessage(msg.Severity, text)
		// A stream ending raised from info to warning is bounded per Xray start;
		// once the budget is spent it drops back to debug.
		if msg.Severity == xrayLog.Severity_Info && severity == xrayLog.Severity_Warning &&
			!l.takePromotedStreamEnd() {
			severity = xrayLog.Severity_Debug
		}
		// Connection endings always reach the log at their classified level:
		// failures stay visible at the default threshold, and routine endings
		// land in the raw debug output rather than disappearing outright.
		if isStreamEndMessage(text) || int32(severity) <= l.logLevel.Load() {
			switch severity {
			case xrayLog.Severity_Debug:
				appLog.Debugf("Xray-Core", "%s", msg.Content)
			case xrayLog.Severity_Info:
				appLog.Infof("Xray-Core", "%s", msg.Content)
			case xrayLog.Severity_Warning:
				appLog.Warnf("Xray-Core", "%s", msg.Content)
			case xrayLog.Severity_Error:
				appLog.Errorf("Xray-Core", "%s", msg.Content)
			case xrayLog.Severity_Unknown:
				appLog.Infof("Xray-Core", "%s", msg.Content)
			default:
				appLog.Infof("Xray-Core", "%s", msg.Content)
			}
		}
	default:
		appLog.Infof("Xray-Core", "%s", msg.String())
	}
}
