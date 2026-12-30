// Package sessionapi is the transport-neutral API for a DobbyVPN session.
//
// It keeps protocol parsing and session lifecycle independent from native UI
// and platform VPN APIs.
package sessionapi

import (
	"context"
	"core/diagnostics"
	"core/iprange"
	"core/log"
	"core/protocol"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Protocol is intentionally a small stable vocabulary used by all bindings.
type Protocol string

const (
	ProtocolOutline     Protocol = "OUTLINE"
	ProtocolXray        Protocol = "XRAY"
	ProtocolTrustTunnel Protocol = "TRUST_TUNNEL"
	ProtocolMieru       Protocol = "MIERU"
)

type State string

const (
	StateIdle       State = "IDLE"
	StateConfigured State = "CONFIGURED"
	StateProbing    State = "PROBING"
	StatePreparing  State = "PREPARING"
	StateConnected  State = "CONNECTED"
	StateStopping   State = "STOPPING"
	StateFailed     State = "FAILED"
)

type FailureCode string

const (
	FailureInvalidArgument FailureCode = "INVALID_ARGUMENT"
	FailureNotFound        FailureCode = "NOT_FOUND"
	FailureConflict        FailureCode = "CONFLICT"
	FailureNotConfigured   FailureCode = "NOT_CONFIGURED"
	FailureStaleGeneration FailureCode = "STALE_GENERATION"
	FailureUnsupported     FailureCode = "UNSUPPORTED"
	FailureMalformedConfig FailureCode = "MALFORMED_CONFIG"
	FailureProbe           FailureCode = "PROBE_FAILED"
	FailurePlatform        FailureCode = "PLATFORM_FAILED"
	FailureNoNetwork       FailureCode = "NO_NETWORK"
	FailureRuntime         FailureCode = "RUNTIME_FAILED"
	FailureCanceled        FailureCode = "CANCELED"
	FailureInternal        FailureCode = "INTERNAL"
	FailureCleanup         FailureCode = "CLEANUP_FAILED"
)

// Error carries a stable caller-facing classification and message.
type Error struct {
	Reason  string
	Code    FailureCode
	Message string
	Cause   error
}

func (e *Error) Error() string {
	message := string(e.Code) + ": " + e.Message
	if e.Cause != nil {
		message += ": " + e.Cause.Error()
	}
	return message
}

func (e *Error) Unwrap() error { return e.Cause }

// CleanupFailure marks a failed rollback. Callers must not start another
// attempt while resources from the previous one may still be owned.
type CleanupFailure struct{ Err error }

func (e *CleanupFailure) Error() string { return "cleanup failed: " + e.Err.Error() }
func (e *CleanupFailure) Unwrap() error { return e.Err }

func failure(code FailureCode, message string) error { return &Error{Code: code, Message: message} }

func failureWithCause(code FailureCode, message string, cause error) error {
	return &Error{Code: code, Message: message, Cause: cause}
}

func CodeOf(err error) FailureCode {
	var cleanup *CleanupFailure
	if errors.As(err, &cleanup) {
		return FailureCleanup
	}
	var target *Error
	if errors.As(err, &target) {
		return target.Code
	}
	return FailureInternal
}

// ProfileSummary is the connection inventory returned by session status.
type ProfileSummary struct {
	Index       int32
	Protocol    Protocol
	Description string
}

type ConfigureResult struct {
	Digest     string
	Sequence   uint64
	Profiles   []ProfileSummary
	SourceKind ConfigSourceKind
}

type StartMode string

const (
	AutoSelect   StartMode = "AUTO_SELECT"
	ProfileIndex StartMode = "PROFILE_INDEX"
)

type StartTarget struct {
	Mode           StartMode
	Index          int
	ReplaceCurrent bool
	Digest         string
}

// Selection identifies a target within one immutable configuration inventory.
type Selection struct {
	Digest string
	Mode   StartMode
	Index  int
}

// profileInventory is replaced as a unit. Once published, its profiles are read-only.
// A saved URL can be visible before any profiles have been accepted.
type profileInventory struct {
	profiles   []RuntimeProfile
	digest     string
	sourceKind ConfigSourceKind
	sourceURL  string
}

func inventoryFromSavedURL(saved []byte) profileInventory {
	source := strings.TrimSpace(string(saved))
	if source == "" {
		return profileInventory{}
	}
	return profileInventory{sourceKind: ConfigSourceURL, sourceURL: source}
}

type pendingStart struct {
	target    StartTarget
	inventory profileInventory
}

type StartResult struct {
	ActivationID uint64
	Generation   uint64
	Sequence     uint64
}

type StopResult struct {
	Generation uint64
	Sequence   uint64
}

// StateChange is a native wake hint. Snapshot remains the source of UI state.
type StateChange struct {
	SessionID         string
	Generation        uint64
	NetworkGeneration uint64
	State             State
	Failure           FailureCode
	// Android reconciles foreground ownership even if its display Snapshot fails.
	Sequence        uint64
	TerminalCleanup bool
	RestorePending  bool
}

type SnapshotResult struct {
	// SavedProfilesVisible is presentation state, independent of Sequence.
	SavedProfilesVisible bool

	OfflineAcceptedAt   string
	SessionID           string
	Sequence            uint64
	Generation          uint64
	ActivationID        uint64
	NetworkGeneration   uint64
	VPNActive           bool
	CanRetry            bool
	State               State
	Configured          bool
	LogsUploadAvailable bool
	Digest              string
	SourceKind          ConfigSourceKind
	SourceURL           string
	SourceError         string
	Profiles            []ProfileSummary
	ActiveDigest        string
	ActiveMode          StartMode
	ActiveIndex         int
	PendingTarget       *Selection
	PendingApproval     *PendingApproval
	CanSwitch           bool
	ActiveProfile       *ProfileSummary
	LastFailure         FailureCode
	LastFailureMessage  string
	FailureAcknowledged bool
	FailureProfile      *ProfileSummary
	CleanupComplete     bool
	Recovering          bool
	PrimaryAction       string

	// PublicIP carries this attempt's before/after public-address observations;
	// nil when no attempt record exists.
	PublicIP *PublicIP

	ServiceRestorePending bool
	// NextRetryAt is when a FAILED session with its tunnel kept retries by
	// itself; zero when no automatic retry is scheduled.
	NextRetryAt time.Time
}

// PublicIP observation states. A measurement starts in PublicIPMeasuring and
// settles to PublicIPObserved or PublicIPUnavailable; "" means not measured yet.
const (
	PublicIPMeasuring   = "measuring"
	PublicIPObserved    = "observed"
	PublicIPUnavailable = "unavailable"
)

// PublicIPMeasurement is one observation of the public address. Value is set
// only when State is PublicIPObserved.
type PublicIPMeasurement struct {
	State string
	Value string
}

// PublicIP holds the before/after observations of one connection attempt.
type PublicIP struct {
	Before PublicIPMeasurement
	After  PublicIPMeasurement
}

// SessionRef is passed to every platform/runtime operation.  It prevents a
// delayed callback from being accidentally applied to a subsequent attempt.
type SessionRef struct {
	SessionID  string
	Generation uint64
}

// RuntimeProfile is deliberately separate from ProfileSummary: it is only
// supplied inside the trusted process to the protocol runtime.
type RuntimeProfile struct {
	Summary ProfileSummary
	Config  protocol.Config
	// ExcludeSet and ExcludeHosts are interpreted once by Go per accepted
	// configuration, shared by all its profiles and remain private to the
	// runtime. Platform shells must not parse routing inputs from the original
	// configuration.
	ExcludeSet   *iprange.Set
	ExcludeHosts []string
}

// Runtime owns protocol process/device work. Implementations must honor ctx;
// cancellation is how Stop prevents a late completion from reconnecting.
type Runtime interface {
	Start(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error)
}

type RuntimeLease interface{ Stop(context.Context) error }

// NetworkRuntime acquires resources whose lifetime spans protocol attempts.
// The reference uses the network generation; Start uses the attempt generation.
// A partial acquisition must return its lease so rollback remains owned.
type NetworkRuntime interface {
	PrepareNetwork(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error)
}

// HealthMonitoringLease is implemented by runtimes which own connected-health
// checks. The runtime applies its own failure threshold and sends at most one
// notification for a lease. Closing the channel means monitoring stopped.
//
// Runtimes without connected-health checks return a plain RuntimeLease.
type HealthMonitoringLease interface {
	RuntimeLease
	HealthFailures() <-chan error
}

// ProbingLease is implemented by health-monitoring leases that can run a
// connected-health check immediately, for example after system wake.
type ProbingLease interface {
	ProbeNow(reason string)
}

// ProxyLease is implemented by runtimes whose lease exposes the connected
// tunnel's authenticated local SOCKS endpoint. The manager observes the public
// address through that endpoint, so the value is the VPN egress on every
// platform, including iOS where the provider's own sockets bypass its tunnel.
type ProxyLease interface {
	RuntimeLease
	ProxyAddr() string
}

// PlatformAdapter owns platform permission and callback registration for one
// network generation. PrepareTunnel is called once per VPN activation.
// ProtectSocket is exposed here so implementations can make failure fatal for
// non-loopback protocol dials.  All callbacks include SessionRef.
type PlatformAdapter interface {
	PrepareTunnel(context.Context, SessionRef) (PlatformLease, error)
	ProtectSocket(context.Context, SessionRef, int) error
	PublishState(context.Context, StateChange)
}

type PlatformLease interface{ Release(context.Context) error }

// DesktopProtection owns the kernel policy that can survive a service process.
// Go user intent determines when the platform may release that policy.
type DesktopProtection interface {
	PrepareRestore(context.Context) error
	Recover(context.Context) (bool, error)
	SetEnabled(context.Context, bool) error
}

// FirstStartProtection rolls back a newly requested desktop guard when every
// candidate fails before the user's first successful connection.
type FirstStartProtection interface {
	RollbackFirstStart(context.Context) error
}

type ManagerOptions struct {
	RestoreLoader      ConfigLoader // Used only before a retained desktop tunnel has been re-established.
	Protection         DesktopProtection
	RetainedProtection bool
	Runtime            Runtime
	Platform           PlatformAdapter
	Loader             ConfigLoader
	SourceStore        SourceStore
	Now                func() time.Time
	// StartupFailure, when set, is reported as the last failure of the initial
	// idle session until the next Start. Nil leaves behavior unchanged.
	StartupFailure error
	// A failed platform recovery requires an explicit Stop before any new work.
	StartupCleanupPending bool
}

type Manager struct {
	restoreLoader  ConfigLoader
	protection     DesktopProtection
	runtime        Runtime
	platform       PlatformAdapter
	loader         ConfigLoader
	sourceStore    SourceStore
	now            func() time.Time
	afterFunc      func(time.Duration, func()) func() bool
	lookupPublicIP publicIPLookup
	initErr        error
	session        *session
}

const (
	autoRecoveryLimit   = 3
	autoRecoveryStable  = 5 * time.Minute
	autoRecoveryMessage = "Automatic reconnect limit reached. Check your connection and connect again."
)

type session struct {
	protectionSetup              *protectionPreparation
	protectionCleanupPending     bool
	cancelRestoreFetch           context.CancelFunc
	cancelRefresh                context.CancelFunc
	activeSubscriptionOperation  int64
	operationPathRevision        int64
	subscriptionAttempts         []*subscriptionAttemptRecord
	loadingSubscriptionOperation int64
	subscriptionPathRevision     int64
	configurationLoads           int
	offlineAcceptedAt            string
	savedProfiles                *savedProfilesUse
	offlineRefreshPending        bool
	offlineRefresh               *offlineRefreshRequest
	retainedProtection           bool
	mu                           sync.Mutex
	closing                      bool
	changed                      chan struct{}
	cleanupBudget                *cleanupBudget

	networkGeneration     uint64
	networkLedger         *ledger
	vpnActive             bool
	pendingApproval       *PendingApproval
	rollbackFirstStart    bool
	stopRequested         bool
	explicitStopRequested bool
	startOriginGeneration uint64
	restoreStopGeneration uint64

	id           string
	state        State
	generation   uint64
	activationID uint64
	attemptID    string
	loaded       profileInventory
	logsEndpoint string
	sourceError  string

	switchOriginGeneration     uint64
	configureRequest           uint64
	restoreEpoch               uint64
	restorePrepared            bool
	serviceRestorePending      bool
	androidRestore             *androidRestoreRequest
	systemRestores             int
	activeInventory            profileInventory
	pending                    *pendingStart
	active                     *ProfileSummary
	lastFailure                FailureCode
	lastFailureMessage         string
	failureProfile             *ProfileSummary
	startupFailure             *Error
	retryStartupRecovery       bool
	cleanupDone                bool
	cleanupFailed              bool
	attemptCtx                 context.Context
	cancel                     context.CancelFunc
	ledger                     *ledger
	activeTarget               StartTarget
	restartAfterCleanup        bool
	failureAfterCleanup        FailureCode
	failureMessageAfterCleanup string
	recovering                 bool
	recoveryOriginGeneration   uint64
	recoveryCount              int
	lastConnectedAt            time.Time
	hasConnectedAt             bool
	lastTransitionAt           time.Time
	sequence                   uint64

	probeGeneration uint64
	prober          ProbingLease
	publicIP        *PublicIP

	autoRetryCount      int
	autoRetryToken      uint64
	autoRetryAt         time.Time
	stopAutoRetry       func() bool
	autoRetryOrigin     uint64 // first generation of the current retry chain
	autoRetryGeneration uint64 // generation started by the last automatic retry
}

// NewManager never starts a real core.  Its default runtime fails with the
// typed UNSUPPORTED result until a binding injects an implementation.
func NewManager(options ManagerOptions) *Manager {
	r := options.Runtime
	if r == nil {
		r = unsupportedRuntime{}
	}
	p := options.Platform
	if p == nil {
		p = noopPlatform{}
	}
	loader := options.Loader
	if loader == nil {
		loader = DefaultConfigLoader{}
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	id, initErr := randomID()
	var loaded profileInventory
	sourceError := ""
	if options.SourceStore != nil {
		saved, err := storedSource(context.Background(), options.SourceStore)
		if err != nil {
			sourceError = fmt.Sprintf("saved configuration URL could not be read: %v", err)
		} else {
			loaded = inventoryFromSavedURL(saved)
		}
	}
	initial := &session{
		retainedProtection:       options.RetainedProtection,
		protectionCleanupPending: options.StartupCleanupPending && options.Protection != nil && options.StartupFailure != nil,
		id:                       id, state: StateIdle, cleanupDone: true, sequence: 1,
		loaded: loaded, sourceError: sourceError, changed: make(chan struct{}),
	}
	if options.RetainedProtection || initial.protectionCleanupPending {
		// Adopt an actionable generation before the control transport opens.
		// All native Stop commands fence a positive generation.
		initial.generation = 1
	}
	if options.StartupFailure != nil {
		initial.retryStartupRecovery = initial.protectionCleanupPending && canRetryStartupRecovery(options.StartupFailure)
		initial.startupFailure = &Error{Code: CodeOf(options.StartupFailure), Message: options.StartupFailure.Error()}
		initial.lastFailure, initial.lastFailureMessage = initial.startupFailure.Code, initial.startupFailure.Message
	}
	return &Manager{
		runtime: r, platform: p, loader: loader, sourceStore: options.SourceStore, now: now, initErr: initErr,
		afterFunc: autoRetryAfterFunc,
		session:   initial, protection: options.Protection, restoreLoader: options.RestoreLoader,
	}
}

// AttachSourceStore installs the native storage adapter after a mobile OS
// bridge has registered. Desktop backends pass their store at construction.
func (m *Manager) AttachSourceStore(ctx context.Context, store SourceStore) error {
	if store == nil {
		return failure(FailureInvalidArgument, "source storage is unavailable")
	}
	s := m.session
	s.mu.Lock()
	if m.sourceStore != nil {
		s.mu.Unlock()
		return nil
	}
	m.sourceStore = store
	s.mu.Unlock()

	saved, err := storedSource(ctx, store)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.sourceError = fmt.Sprintf("saved configuration URL could not be read: %v", err)
	} else if s.loaded.digest == "" && s.loaded.sourceURL == "" && len(saved) > 0 {
		s.loaded = inventoryFromSavedURL(saved)
		s.sourceError = ""
	}
	m.appendLocked(s)
	return nil
}

func loadConfig(ctx context.Context, loader ConfigLoader, rawConfig []byte) (LoadedConfig, parsedConfig, error) {
	loaded, err := loader.Load(ctx, rawConfig)
	if err != nil {
		return LoadedConfig{}, parsedConfig{}, safeConfigError(rawConfig, err)
	}
	parsed, err := parseConfig(loaded.Raw)
	if err != nil {
		var domain *Error
		if errors.As(err, &domain) {
			return LoadedConfig{}, parsedConfig{}, err
		}
		return LoadedConfig{}, parsedConfig{}, failureWithCause(FailureMalformedConfig, "configuration is malformed", err)
	}
	return loaded, parsed, nil
}

func safeConfigError(raw []byte, err error) error {
	if errors.Is(err, context.Canceled) {
		return failureWithCause(FailureCanceled, "configuration loading was canceled", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return failureWithCause(FailureCanceled, "configuration loading timed out", err)
	}
	var domain *Error
	if errors.As(err, &domain) {
		return err
	}
	if sourceSchemeRE.MatchString(strings.TrimSpace(string(raw))) {
		return failureWithCause(FailureInvalidArgument, "configuration URL could not be fetched", err)
	}
	return failureWithCause(FailureInvalidArgument, "configuration could not be loaded", err)
}

func (m *Manager) Configure(ctx context.Context, sessionID string, expectedSequence uint64, rawConfig []byte) (ConfigureResult, error) {
	return m.configure(ctx, sessionID, expectedSequence, rawConfig, nil)
}

type configureIntent uint8

const (
	configureStandard configureIntent = iota
	configureManualSubscription
	configurePassiveSavedSource
)

// ConfigureSubscription accepts a URL submitted by the manual refresh button.
func (m *Manager) ConfigureSubscription(ctx context.Context, sessionID string, expectedSequence uint64, rawConfig []byte) (ConfigureResult, error) {
	return m.configureSource(ctx, sessionID, expectedSequence, rawConfig, nil, configureManualSubscription)
}

// ErrSavedSourceDeferred tells Android to refresh its snapshot without displaying a load error.
var ErrSavedSourceDeferred = errors.New("saved source load deferred for VPN restoration")

// ConfigureSavedSource is a passive refresh from opening Android's Activity.
func (m *Manager) ConfigureSavedSource(ctx context.Context, sessionID string, expectedSequence uint64, rawConfig []byte) (ConfigureResult, error) {
	return m.configureSource(ctx, sessionID, expectedSequence, rawConfig, nil, configurePassiveSavedSource)
}

func (m *Manager) configure(ctx context.Context, sessionID string, expectedSequence uint64, rawConfig []byte, restoreEpoch *uint64) (ConfigureResult, error) {
	return m.configureSource(ctx, sessionID, expectedSequence, rawConfig, restoreEpoch, configureStandard)
}

func (m *Manager) configureSource(ctx context.Context, sessionID string, expectedSequence uint64, rawConfig []byte, restoreEpoch *uint64, intent configureIntent) (ConfigureResult, error) {
	requestCtx := ctx
	manual := intent == configureManualSubscription
	savedSource := intent == configurePassiveSavedSource
	s, err := m.get(sessionID)
	if err != nil {
		return ConfigureResult{}, err
	}
	if err := s.lockAfterProtectionSetup(ctx); err != nil {
		return ConfigureResult{}, err
	}
	if savedSource && (s.osRestorePending() || s.sequence != expectedSequence) {
		s.mu.Unlock()
		return ConfigureResult{}, ErrSavedSourceDeferred
	}
	generation := s.generation
	preloadErr := s.validateSourceLoadLocked(ctx, expectedSequence, restoreEpoch, manual)
	loader := m.loader
	var cancelFetch context.CancelFunc
	if preloadErr == nil {
		ctx, cancelFetch, loader = m.beginSourceLoadLocked(ctx, s, restoreEpoch != nil, manual)
	}
	cache, _ := m.sourceStore.(AcceptedStore)
	request := s.configureRequest
	s.mu.Unlock()
	if preloadErr != nil {
		return ConfigureResult{}, preloadErr
	}

	if manual {
		defer cancelFetch()
	} else if cancelFetch != nil {
		defer s.finishProtectedFetch(request, cancelFetch)
	}
	loaded, parsed, loadErr := m.loadSourceConfiguration(ctx, loader, rawConfig, restoreEpoch != nil, cache)
	s.mu.Lock()
	defer s.mu.Unlock()
	m.finishSourceLoadLocked(s, request)
	if savedSource && (s.osRestorePending() || s.generation != generation) {
		return ConfigureResult{}, ErrSavedSourceDeferred
	}
	if manual {
		s.finishSubscriptionFetchLocked()
		if manualErr := s.validateManualSourceAfterLoad(requestCtx, ctx, loaded, loadErr); manualErr != nil {
			return ConfigureResult{}, manualErr
		}
	}
	if loadErr != nil {
		return ConfigureResult{}, loadErr
	}
	if err := validateRestoreSource(s, restoreEpoch, loaded, rawConfig); err != nil {
		return ConfigureResult{}, err
	}
	if acceptErr := validateConfigureBeforeAccept(ctx, s, request); acceptErr != nil {
		return ConfigureResult{}, acceptErr
	}
	result, acceptErr := m.acceptConfigurationLocked(ctx, s, loaded, parsed, configurationAcceptance{restoring: restoreEpoch != nil})
	if manual && acceptErr != nil {
		return ConfigureResult{}, withSubscriptionSaveReason(acceptErr)
	}
	return result, acceptErr
}

func (m *Manager) finishSourceLoadLocked(s *session, request uint64) {
	s.configurationLoads--
	// A superseded load can outlive Stop and block the next CONNECTED
	// refresh. Recheck only the current owner, never the stale result.
	if desktopOfflineRefresh && request != s.configureRequest && s.configurationLoads == 0 {
		m.scheduleOfflineRefreshLocked(s, connectedRefresh)
	}
}

// validateSourceLoadLocked checks admission while the accepted source and
// configuration request counters still belong to this operation.
func (s *session) validateSourceLoadLocked(ctx context.Context, sequence uint64, restoreEpoch *uint64, manual bool) error {
	if err := validateConfigureBeforeLoad(ctx, s, sequence); err != nil {
		return err
	}
	if restoreEpoch != nil && s.restoreEpoch != *restoreEpoch {
		return failure(FailureConflict, "automatic startup was superseded")
	}
	if !manual {
		return nil
	}
	if err := s.disconnectedSubscriptionLocked(); err != nil {
		return err
	}
	if s.cancelRefresh != nil || s.configurationLoads != 0 {
		return failure(FailureConflict, "a subscription load is already in progress")
	}
	return s.validateSubscriptionFenceLocked(ctx)
}

func (s *session) validateManualSourceAfterLoad(requestCtx, fetchCtx context.Context, loaded LoadedConfig, loadErr error) error {
	if err := s.validateSubscriptionFenceLocked(requestCtx); err != nil {
		return err
	}
	if fetchCtx.Err() != nil && requestCtx.Err() == nil {
		return failure(FailureConflict, "network or session changed during refresh")
	}
	if err := s.disconnectedSubscriptionLocked(); err != nil {
		return err
	}
	if loadErr != nil {
		return refreshLoadError(loadErr)
	}
	if loaded.Kind != ConfigSourceURL {
		return failure(FailureInvalidArgument, "refresh requires a subscription URL")
	}
	return nil
}

func (m *Manager) loadSourceConfiguration(ctx context.Context, loader ConfigLoader, rawConfig []byte, restoring bool, cache AcceptedStore) (LoadedConfig, parsedConfig, error) {
	loaded, parsed, err := loadConfig(ctx, loader, rawConfig)
	if err != nil && restoring && cache != nil && ctx.Err() == nil && isUnreachableLoad(err) {
		return m.loadForRestore(ctx, cache, rawConfig, err)
	}
	return loaded, parsed, err
}

func validateRestoreSource(s *session, epoch *uint64, loaded LoadedConfig, rawConfig []byte) error {
	if epoch == nil {
		return nil
	}
	if loaded.Kind != ConfigSourceURL || loaded.SourceURL != string(rawConfig) {
		return failure(FailureConflict, "automatic startup source changed; connect again")
	}
	if s.restoreEpoch != *epoch {
		return failure(FailureConflict, "automatic startup was superseded")
	}
	return nil
}

func (s *session) finishProtectedFetch(request uint64, cancel context.CancelFunc) {
	cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configureRequest == request {
		s.cancelRestoreFetch = nil
	}
}

func (m *Manager) beginSourceLoadLocked(ctx context.Context, s *session, restoring, manual bool) (context.Context, context.CancelFunc, ConfigLoader) {
	ctx, cancelFetch, loader := m.configurationLoaderLocked(ctx, s, restoring)
	if manual {
		ctx, cancelFetch = s.beginSubscriptionFetchLocked(ctx)
	}
	if manual || restoring {
		loader = freshSubscriptionLoader(loader)
	}
	if !restoring {
		// Desktop eligibility follows the accepted inventory. Active loads
		// block refresh until acceptance, failure or Stop resolves ownership.
		if !desktopOfflineRefresh {
			s.offlineRefreshPending = false
		}
		s.restoreEpoch++
	}
	s.configureRequest++
	s.configurationLoads++
	return ctx, cancelFetch, loader
}

func (m *Manager) configurationLoaderLocked(ctx context.Context, s *session, restoring bool) (context.Context, context.CancelFunc, ConfigLoader) {
	s.cancelConfigFetchLocked()
	if restoring && s.retainedProtection && !s.vpnActive && m.restoreLoader != nil {
		request, cancel := context.WithCancel(ctx)
		s.cancelRestoreFetch = cancel
		return request, cancel, m.restoreLoader
	}
	return ctx, nil, m.loader
}

func (s *session) cancelConfigFetchLocked() {
	s.cancelRefreshLocked()
	s.cancelOfflineRefreshLocked()
	if s.cancelRestoreFetch != nil {
		s.cancelRestoreFetch()
		s.cancelRestoreFetch = nil
	}
}

type configurationAcceptance struct {
	restoring      bool
	offlineRefresh bool
}

func (m *Manager) acceptConfigurationLocked(ctx context.Context, s *session, loaded LoadedConfig, parsed parsedConfig, acceptance configurationAcceptance) (ConfigureResult, error) {
	if err := m.saveConfigurationSourceLocked(ctx, loaded, parsed.digest); err != nil {
		return ConfigureResult{}, err
	}
	s.acceptSavedProfilesLocked(loaded, parsed.digest)
	s.offlineAcceptedAt = loaded.OfflineAcceptedAt
	s.restorePrepared = acceptance.restoring
	s.offlineRefreshPending = loaded.OfflineAcceptedAt != ""
	s.loaded = profileInventory{profiles: parsed.profiles, digest: parsed.digest, sourceKind: loaded.Kind, sourceURL: loaded.SourceURL}
	if s.activeInventory.digest != "" && parsed.digest != s.activeInventory.digest {
		// A changed subscription replaces what a scheduled or running
		// automatic retry would connect.
		m.cancelAutoRetryAttemptLocked(s)
		origin := s.autoRetryOrigin
		m.resetAutoRetryLocked(s)
		if acceptance.offlineRefresh {
			// A refresh changes the inventory in place. The same activation
			// must still honor Stop from its failed generation.
			s.autoRetryOrigin = origin
		}
	}
	s.logsEndpoint = parsed.logsEndpoint
	s.sourceError = ""
	resetConfiguredSessionLocked(s)
	if s.activeInventory.digest == "" {
		s.loaded.retainPolicy()
	} else {
		log.Info("CONFIGURATION", "profile inventory loaded", map[string]any{"loaded_configuration_digest": s.loaded.digest, "profiles": summaries(s.loaded.profiles)})
	}
	m.appendLocked(s)
	result := ConfigureResult{Digest: s.loaded.digest, Sequence: s.sequence, Profiles: summaries(s.loaded.profiles), SourceKind: s.loaded.sourceKind}
	return result, nil
}

// resetConfiguredSessionLocked updates idle inventory without disturbing an active network.
func resetConfiguredSessionLocked(s *session) {
	if s.cleanupDone && !s.cleanupFailed && !s.recovering && s.pending == nil {
		s.active, s.lastFailure, s.lastFailureMessage, s.state = nil, "", "", StateConfigured
		s.explicitStopRequested, s.failureProfile = false, nil
		if s.startupFailure != nil {
			// Reported until the first Start; Configure must not hide it.
			s.lastFailure, s.lastFailureMessage = s.startupFailure.Code, s.startupFailure.Message
		}
		s.activeInventory, s.activeTarget = profileInventory{}, StartTarget{}
		s.recoveryOriginGeneration, s.recoveryCount = 0, 0
	}
}

// saveConfigurationSourceLocked persists the accepted source while the session is locked.
func (m *Manager) saveConfigurationSourceLocked(ctx context.Context, loaded LoadedConfig, digest string) error {
	if m.sourceStore == nil {
		return nil
	}
	if cache, ok := m.sourceStore.(AcceptedStore); ok {
		return m.saveAcceptedSource(ctx, cache, loaded, digest)
	}
	if loaded.Kind == ConfigSourceURL {
		if err := m.sourceStore.Save(ctx, []byte(loaded.SourceURL)); err != nil {
			return failureWithCause(FailurePlatform, "accepted configuration URL could not be saved", err)
		}
	} else if err := m.sourceStore.Clear(ctx); err != nil {
		return failureWithCause(FailurePlatform, "saved configuration URL could not be cleared", err)
	}
	return nil
}

func (m *Manager) saveAcceptedSource(ctx context.Context, cache AcceptedStore, loaded LoadedConfig, digest string) error {
	if loaded.OfflineAcceptedAt != "" {
		return nil
	}
	if loaded.Kind == ConfigSourceURL {
		record := acceptedConfiguration{Version: 1, Source: loaded.SourceURL, Digest: digest, Body: loaded.Raw, AcceptedAt: m.now().UTC()}
		raw, err := json.Marshal(record)
		if err == nil {
			err = cache.SaveAccepted(ctx, raw)
		}
		if err != nil {
			return failureWithCause(FailurePlatform, "accepted configuration could not be saved", err)
		}
		return nil
	}
	// Clear legacy state first so a crash cannot resurrect an older URL.
	if err := m.sourceStore.Clear(ctx); err != nil {
		return failureWithCause(FailurePlatform, "saved configuration URL could not be cleared", err)
	}
	if err := cache.ClearAccepted(ctx); err != nil {
		return failureWithCause(FailurePlatform, "cached configuration could not be cleared", err)
	}
	return nil
}

// Configuration belongs to the application, which may outlive its mobile VPN
// provider. Confirmed provider cleanup permits profile loads while closing still
// fences Start until a new provider explicitly resumes the runtime.
func validateConfigureBeforeLoad(ctx context.Context, s *session, expectedSequence uint64) error {
	if s.sequence != expectedSequence {
		return failure(FailureConflict, "session changed; refresh its snapshot before configuring")
	}
	if s.cleanupFailed || (s.closing && !s.cleanupDone) {
		return failure(FailureConflict, "session is shutting down or cleanup has failed")
	}
	if err := ctx.Err(); err != nil {
		return failureWithCause(FailureCanceled, "configuration was canceled before loading", err)
	}
	return nil
}

func validateConfigureBeforeAccept(ctx context.Context, s *session, request uint64) error {
	if s.configureRequest != request {
		return failure(FailureConflict, "configuration request was superseded")
	}
	if err := ctx.Err(); err != nil {
		return failureWithCause(FailureCanceled, "configuration was canceled before it was accepted", err)
	}
	if s.cleanupFailed || (s.closing && !s.cleanupDone) {
		return failure(FailureConflict, "session is shutting down or cleanup has failed")
	}
	return nil
}

func configurationBlocked(s *session) bool {
	return s.closing || s.pending != nil || s.state == StateProbing || s.state == StatePreparing || s.state == StateConnected || s.state == StateStopping || s.recovering || !s.cleanupDone || s.cleanupFailed
}

func (m *Manager) Start(requestCtx context.Context, sessionID string, expectedSequence uint64, target StartTarget) (StartResult, error) {
	return m.start(requestCtx, sessionID, expectedSequence, target, nil)
}

func (m *Manager) start(requestCtx context.Context, sessionID string, expectedSequence uint64, target StartTarget, restoreEpoch *uint64) (result StartResult, err error) {
	s, err := m.get(sessionID)
	if err != nil {
		return StartResult{}, err
	}
	if contextErr := requestCtx.Err(); contextErr != nil {
		return StartResult{}, failureWithCause(FailureCanceled, "start was canceled before it was accepted", contextErr)
	}
	if setupErr := s.lockAfterProtectionSetup(requestCtx); setupErr != nil {
		return StartResult{}, setupErr
	}
	if restoreEpoch != nil && s.restoreEpoch != *restoreEpoch {
		s.mu.Unlock()
		return StartResult{}, failure(FailureConflict, "automatic startup was superseded")
	}
	if s.sequence != expectedSequence {
		s.mu.Unlock()
		return StartResult{}, failure(FailureConflict, "session changed; refresh its snapshot before starting")
	}
	if s.loaded.digest == "" {
		s.mu.Unlock()
		return StartResult{}, failure(FailureNotConfigured, "configure a session before starting it")
	}
	if canRetry(s) {
		result, err = m.retryLocked(requestCtx, s, target)
		if err == nil {
			s.acceptStartLocked(restoreEpoch)
		}
		s.mu.Unlock()
		return result, err
	}
	if targetErr := validateStartTarget(s, target); targetErr != nil {
		s.mu.Unlock()
		return StartResult{}, targetErr
	}
	if configurationBlocked(s) {
		result, err = m.replaceLocked(requestCtx, s, target)
		if err == nil {
			s.acceptStartLocked(restoreEpoch)
		}
		s.mu.Unlock()
		return result, err
	}
	if err := m.saveActivationLocked(requestCtx, s.loaded, target); err != nil {
		s.mu.Unlock()
		return StartResult{}, err
	}
	s.acceptStartLocked(restoreEpoch)
	s.activationID++
	s.explicitStopRequested, s.failureProfile = false, nil
	// On macOS the user can retry an unsuccessful first activation with
	// ordinary internet restored. Retained and restored networks stay guarded.
	_, rollback := m.protection.(FirstStartProtection)
	s.rollbackFirstStart = rollback && !s.retainedProtection && restoreEpoch == nil
	s.activeInventory = s.loaded
	// A new direct Start supersedes any stop intent from an earlier completed
	// switch. While that switch is active, Stop accepts its origin generation
	// so a UI action racing connection completion still stops the current target.
	s.switchOriginGeneration = 0
	s.activeInventory.retainPolicy()
	s.networkGeneration++
	s.networkLedger = &ledger{}
	s.vpnActive, s.stopRequested = false, false
	s.generation++
	generation := s.generation
	s.startOriginGeneration = generation
	s.restoreStopGeneration = 0
	if request := s.androidRestore; restoreEpoch != nil && request != nil && request.epoch == *restoreEpoch {
		// Stop from a snapshot taken just before Restore acquired a generation
		// must still cancel that same activation.
		s.restoreStopGeneration = request.generation
	}
	attempt := diagnostics.NewAttemptID()
	s.attemptID = attempt
	diagnostics.SetAttemptID(attempt)
	// Accepted work outlives the request and is canceled by Stop or recovery.
	ctx, cancel := context.WithCancel(context.WithoutCancel(requestCtx))
	s.cleanupBudget = &cleanupBudget{}
	s.attemptCtx = ctx
	s.cancel, s.ledger, s.cleanupDone, s.cleanupFailed, s.active, s.lastFailure, s.lastFailureMessage = cancel, &ledger{}, false, false, nil, "", ""
	s.startupFailure = nil
	s.activeTarget, s.restartAfterCleanup, s.failureAfterCleanup = target, false, ""
	s.failureMessageAfterCleanup = ""
	s.recovering, s.recoveryOriginGeneration, s.recoveryCount = false, 0, 0
	s.lastConnectedAt = time.Time{}
	s.hasConnectedAt = false
	m.resetAutoRetryLocked(s)
	// A fresh observation record per user action; automatic continuations keep
	// theirs. An OS restore starts with no reliable direct vantage point, so it
	// records the before value as unavailable instead of delaying preparation.
	before := PublicIPMeasuring
	if restoreEpoch != nil {
		before = PublicIPUnavailable
	}
	s.publicIP = &PublicIP{Before: PublicIPMeasurement{State: before}}
	s.state = StateProbing
	m.appendLocked(s)
	result = StartResult{Generation: generation, Sequence: s.sequence, ActivationID: s.activationID}
	s.mu.Unlock()
	go m.runStart(ctx, s, attempt, generation, target) // #nosec G118 -- generation work intentionally outlives the initiating request and owns its cancel function.
	return result, nil
}

// An accepted manual start supersedes any pending automatic restore.
func (s *session) acceptStartLocked(restoreEpoch *uint64) {
	s.cancelRefreshLocked()
	s.cancelOfflineRefreshLocked()
	s.pendingApproval = nil
	s.restorePrepared = false
	if restoreEpoch == nil {
		s.restoreStopGeneration = 0
		s.restoreEpoch++
		if desktopOfflineRefresh {
			s.offlineRefreshPending = s.offlineAcceptedAt != ""
		}
	}
}

func validateStartTarget(s *session, target StartTarget) error {
	if target.Mode != AutoSelect && target.Mode != ProfileIndex {
		return failure(FailureInvalidArgument, "start mode must be AUTO_SELECT or PROFILE_INDEX")
	}
	if target.Mode == ProfileIndex && (target.Index < 0 || target.Index >= len(s.loaded.profiles)) {
		return failure(FailureInvalidArgument, "profile index is out of range")
	}
	if target.Digest != "" && target.Digest != s.loaded.digest {
		return failure(FailureConflict, "profile inventory changed; refresh its snapshot")
	}
	return nil
}

func (m *Manager) retryLocked(requestCtx context.Context, s *session, target StartTarget) (StartResult, error) {
	if target.ReplaceCurrent || target.Mode != s.activeTarget.Mode ||
		(target.Mode == ProfileIndex && target.Index != s.activeTarget.Index) ||
		(target.Digest != "" && target.Digest != s.activeInventory.digest) {
		return StartResult{}, failure(FailureConflict, "retry requires the saved active selection")
	}
	if err := m.saveActivationLocked(requestCtx, s.activeInventory, s.activeTarget); err != nil {
		return StartResult{}, err
	}
	s.activationID++
	s.explicitStopRequested, s.failureProfile = false, nil
	s.switchOriginGeneration = 0
	m.resetAutoRetryLocked(s)
	// A user Retry starts a fresh record; the automatic retry below keeps the
	// record of the connection it continues.
	s.publicIP = &PublicIP{Before: PublicIPMeasurement{State: PublicIPMeasuring}}
	generation := m.restartFailedLocked(s)
	return StartResult{Generation: generation, Sequence: s.sequence, ActivationID: s.activationID}, nil
}

// restartFailedLocked starts a new attempt for the saved selection on the
// kept network. Retry and the automatic retry both use it.
func (m *Manager) restartFailedLocked(s *session) uint64 {
	s.recoveryCount, s.recoveryOriginGeneration = 0, 0
	ctx, generation, attempt := m.beginAttemptLocked(s, s.activeTarget)
	s.startOriginGeneration = generation
	go m.runStart(ctx, s, attempt, generation, s.activeTarget)
	return generation
}

func (m *Manager) replaceLocked(ctx context.Context, s *session, target StartTarget) (StartResult, error) {
	reason := ""
	switch {
	case !target.ReplaceCurrent:
		reason = "a session is active; request a switch with replace_current"
	case s.cleanupFailed:
		reason = "previous generation has not completed cleanup"
	case s.pending != nil:
		reason = "a profile switch is already pending"
	case s.recovering:
		reason = "session is recovering; wait before switching profiles"
	case s.state == StateStopping:
		reason = "previous generation has not completed cleanup"
	case !canSwitch(s):
		reason = "session cannot switch in its current state"
	}
	if reason != "" {
		log.Warn("SESSION", "start_rejected", map[string]any{
			"replace_current": target.ReplaceCurrent, "can_switch": canSwitch(s),
			logState: s.state, "pending": s.pending != nil, "recovering": s.recovering,
			"cleanup_failed": s.cleanupFailed, logSessionID: s.id,
			logGeneration: s.generation, "activation_id": s.activationID, "reason": reason,
		})
		return StartResult{}, failure(FailureConflict, reason)
	}
	if err := m.saveActivationLocked(ctx, s.loaded, target); err != nil {
		return StartResult{}, err
	}
	s.activationID++
	s.explicitStopRequested, s.failureProfile = false, nil
	m.resetAutoRetryLocked(s)
	s.pending = &pendingStart{target: target, inventory: s.loaded}
	s.switchOriginGeneration = s.generation
	s.state = StateStopping
	s.cleanupBudget.begin()
	s.cancel()
	m.appendLocked(s)
	return StartResult{Generation: s.generation, Sequence: s.sequence, ActivationID: s.activationID}, nil
}

func retryableCleanup(s *session) bool {
	return s.state == StateFailed && s.cleanupFailed && (s.ledger != nil || s.networkLedger != nil)
}

func acceptsStop(s *session, generation uint64) bool {
	return generation != 0 && (generation == s.generation ||
		s.recovering && generation == s.recoveryOriginGeneration || generation == s.switchOriginGeneration || generation == s.startOriginGeneration ||
		generation == s.restoreStopGeneration || autoRetryStopAccepted(s, generation))
}

func (m *Manager) acknowledgeStoppedLocked(s *session, generation uint64) (StopResult, error) {
	// A runtime-owned health failure can finish cleanup before the mobile
	// caller gets to issue its ordinary stop request. Once this exact
	// generation is fully cleaned, stop is an idempotent acknowledgement;
	// it must not turn a clean terminal state into a misleading stale-stop
	// failure. Cleanup failures remain errors and still block restart.
	if s.generation == generation && s.cleanupDone && !s.cleanupFailed && (s.state != StateConfigured || s.restorePrepared || s.retainedProtection) {
		s.recovering, s.restartAfterCleanup, s.recoveryOriginGeneration = false, false, 0
		s.state = StateIdle
		m.appendLocked(s)
		return StopResult{Generation: generation, Sequence: s.sequence}, nil
	}
	err := failure(FailureStaleGeneration, "generation is no longer active")
	return StopResult{}, err
}

func (m *Manager) Stop(ctx context.Context, sessionID string, generation uint64) (StopResult, error) {
	return m.stop(ctx, sessionID, generation, 0, true)
}

// StopActivation stops only the accepted activation, including its continuations.
func (m *Manager) StopActivation(ctx context.Context, sessionID string, generation, activationID uint64) (StopResult, error) {
	if activationID == 0 {
		return StopResult{}, failure(FailureInvalidArgument, "activation_id must be positive")
	}
	return m.stop(ctx, sessionID, generation, activationID, true)
}

// StopActivationForCleanup releases only the captured activation without
// acknowledging its retained failure or clearing an earlier explicit Stop.
// A zero activation ID instead fences the captured generation before any
// activation has been accepted.
func (m *Manager) StopActivationForCleanup(ctx context.Context, sessionID string, generation, activationID uint64) (StopResult, error) {
	return m.stop(ctx, sessionID, generation, activationID, false)
}

func (m *Manager) beginStopLocked(ctx context.Context, s *session, acknowledgeFailure bool) error {
	s.pendingApproval = nil
	if acknowledgeFailure {
		s.explicitStopRequested = true
	}
	log.StageMark("cancel", "stop-requested", s.attemptID, "")
	s.restoreEpoch++
	s.cancelAndroidRestoreLocked()
	m.resetAutoRetryLocked(s)
	s.cancelConfigFetchLocked()
	s.offlineRefreshPending = false
	s.configureRequest++
	// A persistence failure is reported, but cannot prevent the requested
	// release of app-owned protection. OS teardown does not call this path.
	return m.stopActivationLocked(ctx)
}

func (m *Manager) stop(ctx context.Context, sessionID string, generation, activationID uint64, acknowledgeFailure bool) (result StopResult, err error) {
	s, err := m.get(sessionID)
	if err != nil {
		return StopResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	generation, pendingRestore, err := resolveStopGenerationLocked(s, generation, activationID, acknowledgeFailure)
	if err != nil {
		return StopResult{}, err
	}
	persistErr := m.beginStopLocked(ctx, s, acknowledgeFailure)
	if pendingRestore && s.cleanupDone && !s.vpnActive {
		m.appendLocked(s)
		return StopResult{Generation: generation, Sequence: s.sequence}, persistErr
	}
	if setup := s.protectionSetup; setup != nil {
		// The preparation worker owns any late installation and disarms it
		// before admitting another Configure or Start.
		s.restorePrepared = false
		if setup.cleanup == nil {
			s.cleanupBudget = &cleanupBudget{}
			setup.cleanup = s.cleanupBudget.begin()
			setup.cancel()
		}
		s.stopRequested = true
		s.cleanupDone = false
		m.appendLocked(s)
		return StopResult{Generation: generation, Sequence: s.sequence}, persistErr
	}
	defer func() { s.restorePrepared = false }()
	persistErr = errors.Join(persistErr, m.releaseProtectionLocked(ctx, s))
	defer func() { err = errors.Join(err, persistErr) }()
	// A stop from cleanup may arrive just after its replacement is reserved.
	generation = s.generation
	s.stopRequested = true
	s.switchOriginGeneration = 0
	if s.pending != nil {
		s.pending = nil
		m.appendLocked(s)
	}
	if retryableCleanup(s) {
		// Only a completed failed cleanup may be retried. The previous worker
		// has returned; the retained ledger serializes the same owner's retry.
		s.cleanupBudget = &cleanupBudget{}
		s.cleanupBudget.begin()
		s.state, s.cleanupFailed = StateStopping, false
		m.appendLocked(s)
		go m.finish(s, generation, nil)
		return StopResult{Generation: generation, Sequence: s.sequence}, nil
	}
	if s.state == StateFailed && s.vpnActive && !s.cleanupFailed {
		s.cleanupBudget = &cleanupBudget{}
		s.cleanupBudget.begin()
		s.state = StateStopping
		m.appendLocked(s)
		go m.finish(s, generation, nil)
		return StopResult{Generation: generation, Sequence: s.sequence}, nil
	}
	if s.state == StateIdle || s.state == StateConfigured || s.state == StateFailed {
		return m.acknowledgeStoppedLocked(s, generation)
	}
	result = StopResult{Generation: generation, Sequence: s.sequence}
	if s.recovering || s.recoveryOriginGeneration != 0 {
		// A Stop during health-triggered teardown cancels the queued retry even
		// though the cleanup worker already owns the STOPPING transition.
		s.recovering, s.restartAfterCleanup = false, false
		s.recoveryOriginGeneration = 0
	}
	if s.state != StateStopping {
		s.state = StateStopping
		s.cleanupBudget.begin()
		m.appendLocked(s)
		result.Sequence = s.sequence
		if s.cancel != nil {
			s.cancel()
		}
		// The attempt worker owns acquisition and cleanup. A late native Start
		// keeps this generation STOPPING until that worker can release its lease.
	}
	return result, nil
}

func resolveStopGenerationLocked(s *session, generation, activationID uint64, acknowledgeFailure bool) (resolvedGeneration uint64, restorePending bool, err error) {
	if !acknowledgeFailure && activationID == 0 {
		if s.activationID != 0 {
			return 0, false, failure(FailureConflict, "activation was replaced")
		}
		if generation != s.generation {
			return 0, false, failure(FailureStaleGeneration, "generation is not active for this session")
		}
	}
	if activationID != 0 {
		if s.activationID != activationID {
			return 0, false, failure(FailureConflict, "activation was replaced")
		}
		generation = s.generation
	}
	pendingRestore := s.androidRestore != nil && s.androidRestore.generation == generation &&
		s.androidRestore.epoch == s.restoreEpoch
	if !pendingRestore && !acceptsStop(s, generation) {
		return 0, false, failure(FailureStaleGeneration, "generation is not active for this session")
	}
	// A Stop from the Android restore snapshot still belongs to this
	// activation when tunnel setup fails and finishes before Stop arrives.
	if generation != 0 && generation == s.restoreStopGeneration {
		generation = s.generation
	}
	if !pendingRestore && stopGenerationInactive(s, generation) {
		return 0, false, failure(FailureStaleGeneration, "generation is no longer active")
	}
	return generation, pendingRestore, nil
}

// stopGenerationInactive is evaluated while holding the session mutex.
func stopGenerationInactive(s *session, generation uint64) bool {
	if s.protectionSetup != nil || s.protectionCleanupPending {
		return false
	}
	if s.state != StateIdle && s.state != StateConfigured && s.state != StateFailed {
		return false
	}
	if retryableCleanup(s) || (s.state == StateFailed && s.vpnActive && !s.cleanupFailed) {
		return false
	}
	return s.generation != generation || !s.cleanupDone || s.cleanupFailed || (s.state == StateConfigured && !s.restorePrepared && !s.retainedProtection)
}

// ProtectSocket is the session API path for platform socket protection.
// Runtimes normally receive this as a closure from their binding before each
// non-loopback protocol dial. A protection failure aborts that dial.
func (m *Manager) ProtectSocket(ctx context.Context, ref SessionRef, fd int, loopback bool) (err error) {
	if fd < 0 {
		return failure(FailureInvalidArgument, "socket descriptor must be non-negative")
	}
	s, err := m.get(ref.SessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	valid := s.generation == ref.Generation && !s.stopRequested && (s.state == StateProbing || s.state == StatePreparing || s.state == StateConnected)
	networkRef := SessionRef{SessionID: s.id, Generation: s.networkGeneration}
	s.mu.Unlock()
	if !valid {
		return failure(FailureStaleGeneration, "socket protection belongs to a stale generation")
	}
	if loopback {
		return nil
	}
	if err := m.platform.ProtectSocket(ctx, networkRef, fd); err != nil {
		return wrapFailure(FailurePlatform, err)
	}
	return nil
}

// reportHealthFailure cleans up a failed connected generation and restarts the
// same target. AUTO_SELECT may fail over to another profile; PROFILE_INDEX
// restarts the profile it was started with.
func (m *Manager) reportHealthFailure(s *session, generation uint64, cause error) {
	if cause == nil {
		cause = errors.New("connected health check failed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation == 0 || generation != s.generation || s.state != StateConnected {
		return
	}
	m.prepareHealthRecoveryLocked(s, generation, cause)
	s.state = StateStopping
	m.appendLocked(s)
	if s.cancel != nil {
		s.cancel()
	}
}

func (m *Manager) prepareHealthRecoveryLocked(s *session, generation uint64, cause error) {
	healthFailure := fmt.Sprintf("connected health check failed: %v", cause)
	if s.recovering && s.lastFailureMessage != "" {
		healthFailure = s.lastFailureMessage + "; " + healthFailure
	}
	s.explicitStopRequested = false
	if s.active != nil {
		s.failureProfile = s.active
	}
	s.lastFailure = FailureRuntime
	s.lastFailureMessage = healthFailure
	if s.hasConnectedAt && m.now().Sub(s.lastConnectedAt) >= autoRecoveryStable {
		s.recoveryCount = 0
		s.recoveryOriginGeneration = 0
	}
	if s.recoveryCount < autoRecoveryLimit {
		s.recoveryCount++
		s.restartAfterCleanup = true
		s.recovering = true
		if s.recoveryOriginGeneration == 0 {
			s.recoveryOriginGeneration = generation
		}
		return
	}
	s.failureAfterCleanup = FailureRuntime
	s.failureMessageAfterCleanup = fmt.Sprintf("%s: %s", autoRecoveryMessage, healthFailure)
	s.recovering = false
	s.recoveryOriginGeneration = 0
}

// NetworkEvent reports a system wake or network-path change. When a connected
// generation is monitored it triggers an immediate health check. An offline inventory can request
// one fresh load through the current protected connection.
func (m *Manager) NetworkEvent(_ context.Context, sessionID, reason string) error {
	return m.networkEvent(sessionID, reason, true)
}

// DesktopNetworkEvent runs the debounced health work. The watcher already
// fenced subscription work at the time it observed the system notification.
func (m *Manager) DesktopNetworkEvent(reason string) error {
	return m.networkEvent("", reason, false)
}

func (m *Manager) networkEvent(sessionID, reason string, cancelSubscription bool) error {
	s, err := m.get(sessionID)
	if err != nil {
		return err
	}
	if len(reason) > 64 {
		reason = reason[:64]
	}
	// A wake or path change may mean another network: endpoint answers kept
	// for DNS failures must not carry over.
	if network, ok := m.runtime.(interface{ NetworkChanged() }); ok {
		network.NetworkChanged()
	}
	s.mu.Lock()
	if cancelSubscription {
		s.cancelRefreshLocked()
	}
	state, generation := s.state, s.generation
	if desktopOfflineRefresh {
		m.scheduleOfflineRefreshLocked(s, desktopNetworkRefresh)
	} else {
		m.scheduleOfflineRefreshLocked(s, mobileNetworkRefresh)
	}
	probe := s.prober != nil && s.probeGeneration == generation && state == StateConnected && !s.stopRequested
	if probe {
		s.prober.ProbeNow(reason)
	}
	s.mu.Unlock()
	log.Info("SESSION", "network event", map[string]any{"reason": reason, logState: string(state), logGeneration: generation, "probe": probe})
	return nil
}

func (m *Manager) Snapshot(_ context.Context, sessionID string) (result SnapshotResult, err error) {
	s, err := m.get(sessionID)
	if err != nil {
		return SnapshotResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result = snapshotLocked(s)
	return result, nil
}

func (m *Manager) prepareNetwork(ctx context.Context, s *session) error {
	s.mu.Lock()
	if s.vpnActive {
		s.mu.Unlock()
		return nil
	}
	ref := SessionRef{SessionID: s.id, Generation: s.networkGeneration}
	profile := s.activeInventory.profiles[0]
	if s.activeTarget.Mode == ProfileIndex {
		profile = s.activeInventory.profiles[s.activeTarget.Index]
	}
	work := s.networkLedger
	acquisitionCtx, retireApproval := m.acquisitionApprovalLocked(ctx, s)
	s.mu.Unlock()
	defer retireApproval()
	platform, err := m.platform.PrepareTunnel(acquisitionCtx, ref)
	if platform != nil {
		work.push(platform.Release)
	}
	if err != nil {
		return wrapFailure(FailurePlatform, err)
	}
	if platform == nil {
		return failure(FailurePlatform, "platform returned an empty network lease")
	}
	if networkRuntime, ok := m.runtime.(NetworkRuntime); ok {
		network, err := networkRuntime.PrepareNetwork(acquisitionCtx, ref, profile)
		if network != nil {
			work.push(network.Stop)
		}
		if err != nil {
			return wrapFailure(FailurePlatform, err)
		}
		if network == nil {
			return failure(FailurePlatform, "runtime returned an empty network lease")
		}
	}
	retireApproval()
	s.mu.Lock()
	s.vpnActive = true
	if m.protection != nil && !s.stopRequested && !s.closing {
		s.retainedProtection = true
	}
	m.appendLocked(s)
	s.mu.Unlock()
	return ctx.Err()
}

// runStart owns acquisition and cleanup, including canceled late callbacks.
func (m *Manager) runStart(ctx context.Context, s *session, attempt string, generation uint64, target StartTarget) {
	ended := log.StageBegin("connect", "connect", attempt)
	defer func() { ended(connectOutcome(s, generation)) }()
	ctx = context.WithValue(ctx, cleanupBudgetKey{}, s.cleanupBudget)
	// Measure before the tunnel takes over routing, so the "before" value can
	// never be observed through the VPN egress.
	m.measurePublicIPBefore(ctx, s)
	if err := m.prepareNetwork(ctx, s); err != nil {
		m.finish(s, generation, err)
		return
	}
	s.mu.Lock()
	profiles := s.activeInventory.profiles
	s.mu.Unlock()
	if target.Mode == ProfileIndex {
		profiles = profiles[target.Index : target.Index+1]
	}
	var candidateErrors []error
	for index, profile := range profiles {
		var prepareErr error
		ctx, generation, prepareErr = prepareCandidate(ctx, s, index, generation)
		if prepareErr != nil {
			m.finish(s, generation, prepareErr)
			return
		}
		state := StateProbing
		if target.Mode == ProfileIndex {
			state = StatePreparing
		}
		if !m.advance(s, generation, state, &profile.Summary) {
			m.finish(s, generation, failure(FailureCanceled, "attempt stopped"))
			return
		}
		ref := SessionRef{SessionID: s.id, Generation: generation}
		lease, err := m.runtime.Start(ctx, ref, profile)
		if lease != nil {
			s.ledger.push(lease.Stop)
		}
		invalidLease := err == nil && lease == nil
		if invalidLease {
			err = failure(FailureRuntime, "runtime returned an empty lease")
		}
		if err == nil && ctx.Err() == nil {
			if m.advanceConnected(s, generation, &profile.Summary, lease) {
				m.startPublicIPAfter(ctx, s, lease)
				m.waitForAttemptEnd(ctx, s, generation, lease)
				m.finish(s, generation, nil)
				return
			}
			m.finish(s, generation, canceledStart(ctx))
			return
		}
		candidateError := errors.Join(err, ctx.Err())
		if target.Mode == AutoSelect && !invalidLease {
			candidateError = fmt.Errorf("profile %d (%s): %w", profile.Summary.Index, profile.Summary.Protocol, candidateError)
		}
		candidateErrors = append(candidateErrors, candidateError)
		if CodeOf(err) == FailureCleanup {
			m.finish(s, generation, wrapFailure(FailureCleanup, errors.Join(candidateErrors...)))
			return
		}
		if cleanupErr := s.ledger.release(m.cleanupContext(s)); cleanupErr != nil {
			m.finish(s, generation, wrapFailure(FailureCleanup, errors.Join(errors.Join(candidateErrors...), cleanupErr)))
			return
		}
		if ctx.Err() != nil {
			m.finish(s, generation, failureWithCause(FailureCanceled, "start was canceled", errors.Join(candidateErrors...)))
			return
		}
		if invalidLease || target.Mode == ProfileIndex {
			m.finish(s, generation, wrapFailure(FailureRuntime, errors.Join(candidateErrors...)))
			return
		}
	}
	m.finish(s, generation, failureWithCause(FailureProbe, "no configured profile became ready", errors.Join(candidateErrors...)))
}

// canceledStart is the cause for a ready attempt whose connection was not
// published because it was canceled after its last check, for example by a
// subscription change. Nil when the attempt was not canceled.
func canceledStart(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return failureWithCause(FailureCanceled, "start was canceled", err)
	}
	return nil
}

func prepareCandidate(ctx context.Context, s *session, index int, generation uint64) (attemptContext context.Context, attemptGeneration uint64, err error) {
	if index == 0 {
		return ctx, generation, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopRequested || ctx.Err() != nil {
		return ctx, generation, failure(FailureCanceled, "attempt stopped")
	}
	s.generation++
	s.cleanupBudget = &cleanupBudget{}
	return context.WithValue(ctx, cleanupBudgetKey{}, s.cleanupBudget), s.generation, nil
}

// waitForAttemptEnd keeps cleanup with the worker that acquired the lease.
func (m *Manager) waitForAttemptEnd(ctx context.Context, s *session, generation uint64, lease RuntimeLease) {
	defer func() {
		s.mu.Lock()
		if s.probeGeneration == generation {
			s.prober, s.probeGeneration = nil, 0
		}
		s.mu.Unlock()
	}()
	var failures <-chan error
	if monitored, ok := lease.(HealthMonitoringLease); ok {
		failures = monitored.HealthFailures()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case cause, ok := <-failures:
			if !ok {
				failures = nil
				continue
			}
			if cause != nil {
				m.reportHealthFailure(s, generation, cause)
				return
			}
		}
	}
}

func (m *Manager) advance(s *session, generation uint64, state State, profile *ProfileSummary) bool {
	return m.advanceWithLease(s, generation, state, profile, nil)
}

func (m *Manager) advanceConnected(s *session, generation uint64, profile *ProfileSummary, lease RuntimeLease) bool {
	return m.advanceWithLease(s, generation, StateConnected, profile, lease)
}

func (m *Manager) advanceWithLease(s *session, generation uint64, state State, profile *ProfileSummary, lease RuntimeLease) bool {
	s.mu.Lock()
	if s.generation != generation || s.state == StateStopping || s.stopRequested ||
		s.attemptCtx != nil && s.attemptCtx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	s.state, s.active = state, cloneSummaryPtr(profile)
	if state == StateConnected {
		// Register before publishing CONNECTED so an event observing that state
		// can always reach this generation's health monitor.
		s.prober, s.probeGeneration = nil, 0
		if prober, ok := lease.(ProbingLease); ok {
			s.prober, s.probeGeneration = prober, generation
		}
		s.startOriginGeneration = 0
		s.lastConnectedAt = m.now()
		s.hasConnectedAt = true
		m.connectedForAutoRetryLocked(s)
		s.rollbackFirstStart = false
		s.lastFailure, s.lastFailureMessage = "", ""
		s.explicitStopRequested, s.failureProfile = false, nil
		s.recovering = false
		s.recoveryOriginGeneration = 0
	}
	m.appendLocked(s)
	// Reserve the refresh before CONNECTED becomes observable to a
	// concurrent source load finishing or a network path callback.
	if state == StateConnected && desktopOfflineRefresh {
		m.scheduleOfflineRefreshLocked(s, connectedRefresh)
	}
	s.mu.Unlock()
	return true
}

func attemptActive(state State) bool {
	switch state {
	case StateProbing, StatePreparing, StateConnected, StateStopping:
		return true
	case StateIdle, StateConfigured, StateFailed:
		return false
	}
	return false
}

// finish retires only the attempt unless Stop or incomplete activation requires
// network release. A failed cleanup retains both ledgers and blocks replacement.
func (m *Manager) finish(s *session, generation uint64, cause error) {
	s.mu.Lock()
	if s.generation != generation || !attemptActive(s.state) {
		s.mu.Unlock()
		return
	}
	work := s.ledger
	s.mu.Unlock()
	releaseNetwork, cleanupErr := m.retireFinishedResources(s, work, cause)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation {
		return
	}
	if releaseNetwork && cleanupErr == nil {
		cleanupErr = m.recoverPartialProtectionLocked(s, cause)
	}
	s.attemptCtx, s.cancel = nil, nil
	s.cleanupFailed = cleanupErr != nil || CodeOf(cause) == FailureCleanup
	if s.cleanupFailed {
		s.explicitStopRequested = false
		if s.active != nil {
			s.failureProfile = s.active
		}
		s.pending = nil
		s.restartAfterCleanup, s.recovering = false, false
		s.failureAfterCleanup, s.failureMessageAfterCleanup = "", ""
		s.state, s.active, s.lastFailure = StateFailed, nil, FailureCleanup
		s.lastFailureMessage = errorMessage(errors.Join(cause, cleanupErr))
		s.cleanupDone = false
		s.publicIP = nil
		m.appendLocked(s)
		return
	}
	s.ledger = nil
	if releaseNetwork {
		s.networkLedger, s.vpnActive = nil, false
	}
	// A Stop that arrived during attempt cleanup still owns network release.
	if !releaseNetwork && (s.stopRequested || s.closing) {
		s.state = StateStopping
		go m.finish(s, generation, nil)
		return
	}
	s.cleanupBudget.finish()
	s.cleanupDone = !s.vpnActive
	if s.stopRequested || s.closing {
		s.state, s.active = StateIdle, nil
		s.pending = nil
		s.recovering, s.restartAfterCleanup = false, false
		s.recoveryOriginGeneration, s.startOriginGeneration, s.restoreStopGeneration = 0, 0, 0
		s.publicIP = nil
		m.appendLocked(s)
		return
	}
	if s.vpnActive && (s.restartAfterCleanup || s.pending != nil) {
		target := s.activeTarget
		if s.pending != nil {
			target = s.pending.target
			s.activeInventory = s.pending.inventory
			s.pending = nil
			s.recoveryCount = 0
			s.activeInventory.retainPolicy(log.DesktopTunnelPolicyKey)
			// A user switch is a new user action: it starts a fresh record. A
			// health-recovery restart keeps the current connection's record.
			s.publicIP = &PublicIP{Before: PublicIPMeasurement{State: PublicIPMeasuring}}
		}
		ctx, next, attempt := m.beginAttemptLocked(s, target)
		go m.runStart(ctx, s, attempt, next, target)
		return
	}
	m.finishProtectedFailureLocked(s, cause)
}

func (m *Manager) recoverPartialProtectionLocked(s *session, cause error) error {
	// Preparation can install the base policy before the network lease is
	// ready. After rollback, inspect the kernel under the same intent lock as
	// Stop so a surviving guard remains visible and can be released.
	if m.shouldRollbackFirstStart(s, cause) {
		ctx := s.cleanupBudget.begin()
		if err := errors.Join(m.stopActivationLocked(ctx), m.protection.(FirstStartProtection).RollbackFirstStart(ctx)); err != nil {
			return err
		}
		s.retainedProtection, s.rollbackFirstStart = false, false
		return nil
	}
	if cause != nil && !s.vpnActive && !s.stopRequested && !s.closing && m.protection != nil {
		retained, err := m.protection.Recover(s.cleanupBudget.begin())
		s.retainedProtection = retained
		return err
	}
	return nil
}

func (m *Manager) finishProtectedFailureLocked(s *session, cause error) {
	message := errorMessage(cause)
	code := CodeOf(cause)
	if s.failureAfterCleanup != "" {
		code, message = s.failureAfterCleanup, s.failureMessageAfterCleanup
	} else if s.recovering && s.lastFailureMessage != "" {
		message = s.lastFailureMessage + "; automatic recovery failed: " + message
	}
	s.explicitStopRequested = false
	if s.active != nil {
		s.failureProfile = s.active
	}
	s.state, s.active, s.lastFailure, s.lastFailureMessage = StateFailed, nil, code, message
	s.recovering, s.recoveryOriginGeneration = false, 0
	s.failureAfterCleanup, s.failureMessageAfterCleanup = "", ""
	m.scheduleAutoRetryLocked(s, cause)
	if s.autoRetryAt.IsZero() {
		// No continuation is scheduled, so the attempt is over and its
		// observations must not present as the current connection's values.
		s.publicIP = nil
	} else if s.publicIP != nil {
		// The record is kept for the scheduled continuation, but the dead
		// generation's through-tunnel observation is no longer current.
		s.publicIP.After = PublicIPMeasurement{}
	}
	m.appendLocked(s)
}

func (m *Manager) shouldRollbackFirstStart(s *session, cause error) bool {
	return cause != nil && s.rollbackFirstStart && !s.stopRequested && !s.closing && s.pending == nil && !s.restartAfterCleanup
}

func (m *Manager) retireFinishedResources(s *session, work *ledger, cause error) (releaseNetwork bool, cleanupErr error) {
	disconnectEnd := log.StageBegin("disconnect", "disconnect", "")
	defer func() { disconnectEnd(stageResult(cleanupErr)) }()
	if work != nil && CodeOf(cause) != FailureCleanup {
		end := log.StageBegin("cleanup", "attempt-ledger", "")
		cleanupErr = work.release(m.cleanupContext(s))
		end(stageResult(cleanupErr))
	}
	s.mu.Lock()
	releaseNetwork = s.stopRequested || s.closing || !s.vpnActive || m.shouldRollbackFirstStart(s, cause)
	network := s.networkLedger
	s.mu.Unlock()
	if cleanupErr == nil && CodeOf(cause) != FailureCleanup && releaseNetwork && network != nil {
		end := log.StageBegin("cleanup", "network-ledger", "")
		cleanupErr = network.release(m.cleanupContext(s))
		end(stageResult(cleanupErr))
	}
	return releaseNetwork, cleanupErr
}

// connectOutcome states how one start attempt ended, for its timeline record.
func connectOutcome(s *session, generation uint64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation {
		return "superseded"
	}
	if s.lastFailure != "" {
		return "failed:" + string(s.lastFailure)
	}
	if s.stopRequested || s.closing || s.state == StateStopping {
		return "canceled"
	}
	if s.state == StateConnected {
		return "ok"
	}
	return string(s.state)
}

// stageResult names one finished stage outcome.
func stageResult(err error) string {
	if err != nil {
		return "failed"
	}
	return "ok"
}

func (m *Manager) beginAttemptLocked(s *session, target StartTarget) (attemptContext context.Context, generation uint64, attempt string) {
	s.pendingApproval = nil
	s.generation++
	// A continued attempt keeps its record but must not present the previous
	// generation's through-tunnel observation as current while the new
	// connection is still being established.
	if s.publicIP != nil {
		s.publicIP.After = PublicIPMeasurement{}
	}
	attempt = diagnostics.NewAttemptID()
	s.attemptID = attempt
	diagnostics.SetAttemptID(attempt)
	ctx, cancel := context.WithCancel(context.Background())
	s.cleanupBudget = &cleanupBudget{}
	s.attemptCtx = ctx
	s.cancel, s.ledger = cancel, &ledger{}
	s.cleanupDone, s.cleanupFailed, s.stopRequested = false, false, false
	s.active, s.activeTarget = nil, target
	s.restartAfterCleanup, s.failureAfterCleanup = false, ""
	s.failureMessageAfterCleanup = ""
	s.state = StateProbing
	m.appendLocked(s)
	return ctx, s.generation, attempt
}

func (config profileInventory) retainPolicy(keepDetails ...string) {
	excluded := map[string]any{"ranges": config.profiles[0].ExcludeSet.Len(), "hosts": len(config.profiles[0].ExcludeHosts), "sha256": config.profiles[0].ExcludeSet.Hash()}
	if err := log.SetPolicy(config.digest, map[string]any{"exclude_ips": excluded, "profiles": summaries(config.profiles)}, keepDetails...); err != nil {
		log.Error("CONFIGURATION", "retain routing policy diagnostics failed", map[string]any{"cause": err.Error(), "configuration_digest": config.digest})
	}
}

func (s *session) notifySnapshotLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (m *Manager) appendLocked(s *session) {
	if s.state != StateProbing && s.state != StatePreparing {
		s.pendingApproval = nil
	}
	s.sequence++
	s.notifySnapshotLocked()
	now := m.now()
	digest := s.activeInventory.digest
	if digest == "" {
		digest = s.loaded.digest
	}
	details := map[string]any{logSessionID: s.id, logGeneration: s.generation, "configuration_digest": digest, "loaded_configuration_digest": s.loaded.digest, "sequence": s.sequence, logState: s.state, "cleanup_complete": s.cleanupDone, "vpn_active": s.vpnActive, "network_generation": s.networkGeneration, "recovering": s.recovering, "active_profile": s.active}
	if s.pendingApproval != nil {
		details["pending_approval_kind"] = s.pendingApproval.Kind
	}
	if !s.lastTransitionAt.IsZero() {
		details["previous_state_duration_ms"] = now.Sub(s.lastTransitionAt).Milliseconds()
	}
	s.lastTransitionAt = now
	log.SetCorrelation(log.Correlation{SessionID: s.id, Generation: s.generation, ConfigurationDigest: digest})
	if s.lastFailure != "" {
		details["failure_code"], details["cause"] = s.lastFailure, s.lastFailureMessage
		log.Error("SESSION", "session state changed", details)
	} else {
		log.Info("SESSION", "session state changed", details)
	}
	m.platform.PublishState(context.Background(), StateChange{
		SessionID: s.id, Generation: s.generation, NetworkGeneration: s.networkGeneration, State: s.state, Failure: s.lastFailure,
		Sequence: s.sequence, TerminalCleanup: s.foregroundTerminal(), RestorePending: s.restorePendingLocked(),
	})
}

func (m *Manager) get(id string) (*session, error) {
	s := m.session
	if s == nil || s.id == "" {
		return nil, failureWithCause(FailureInternal, "could not allocate a session ID", m.initErr)
	}
	if id != "" && id != s.id {
		return nil, failure(FailureNotFound, "session owner has restarted")
	}
	return s, nil
}
func snapshotLocked(s *session) SnapshotResult {
	var pending *Selection
	if s.pending != nil {
		pending = &Selection{Digest: s.pending.inventory.digest, Mode: s.pending.target.Mode, Index: s.pending.target.Index}
	}
	acknowledged := s.explicitStopRequested && s.cleanupDone && !s.cleanupFailed &&
		!s.vpnActive && !s.retainedProtection && !s.protectionCleanupPending && s.protectionSetup == nil &&
		(s.state == StateIdle || s.state == StateConfigured || s.state == StateFailed)
	return SnapshotResult{
		SessionID: s.id, Sequence: s.sequence, Generation: s.generation, ActivationID: s.activationID, State: s.state,
		VPNActive: s.vpnActive, NetworkGeneration: s.networkGeneration, CanRetry: canRetry(s),
		Configured: s.loaded.digest != "", LogsUploadAvailable: s.logsEndpoint != "", Digest: s.loaded.digest, SourceKind: s.loaded.sourceKind, SourceURL: s.loaded.sourceURL, SourceError: s.sourceError,
		ActiveDigest: s.activeInventory.digest, ActiveMode: s.activeTarget.Mode, ActiveIndex: s.activeTarget.Index, PendingTarget: pending, CanSwitch: canSwitch(s),
		PendingApproval: clonePendingApproval(s.pendingApproval),
		Profiles:        summaries(s.loaded.profiles),
		ActiveProfile:   cloneSummaryPtr(s.active), LastFailure: s.lastFailure,
		LastFailureMessage: s.lastFailureMessage, CleanupComplete: s.cleanupDone,
		FailureAcknowledged: acknowledged, FailureProfile: cloneSummaryPtr(s.failureProfile),
		Recovering: s.recovering, PrimaryAction: primaryActionLocked(s),
		ServiceRestorePending: s.restorePendingLocked(), OfflineAcceptedAt: s.offlineAcceptedAt,
		SavedProfilesVisible: s.savedProfilesVisibleLocked(),
		NextRetryAt:          s.autoRetryAt, PublicIP: snapshotPublicIP(s),
	}
}

func (s *session) foregroundTerminal() bool {
	// Accepting an inventory after cleanup can replace an undelivered IDLE.
	return s.cleanupDone && !s.vpnActive && !s.recovering && s.pending == nil &&
		(s.state == StateIdle || s.state == StateConfigured || s.state == StateFailed)
}

func (s *session) osRestorePending() bool {
	return s.androidRestore != nil || s.systemRestores != 0
}

func canSwitch(s *session) bool {
	return !s.closing && s.state == StateConnected && !s.recovering && s.pending == nil && !s.cleanupFailed
}

func canRetry(s *session) bool {
	return !s.closing && s.state == StateFailed && s.vpnActive && !s.cleanupFailed && s.ledger == nil
}

const primaryActionStop = "STOP"
const logGeneration = "generation"
const logState = "state"
const logSessionID = "session_id"

func primaryActionLocked(s *session) string {
	if s.canStopIdleAndroidRestore() {
		return primaryActionStop
	}
	if canRetry(s) {
		return "RETRY"
	}
	if s.protectionCleanupPending || s.protectionSetup != nil || s.retainedProtection && !s.vpnActive && s.state != StateStopping || s.state == StateFailed && s.cleanupFailed {
		return primaryActionStop
	}
	if s.pending != nil {
		return primaryActionStop
	}
	if s.state == StateProbing || s.state == StatePreparing || s.state == StateConnected || s.recovering {
		return primaryActionStop
	}
	if s.state != StateStopping && s.cleanupDone && !s.cleanupFailed {
		return "START"
	}
	return "NONE"
}

func (s *session) canStopIdleAndroidRestore() bool {
	return s.androidRestore != nil && s.androidRestore.epoch == s.restoreEpoch && s.cleanupDone && !s.vpnActive
}

func summaries(in []RuntimeProfile) []ProfileSummary {
	out := make([]ProfileSummary, len(in))
	for i := range in {
		out[i] = in[i].Summary
	}
	return out
}
func cloneSummaryPtr(in *ProfileSummary) *ProfileSummary {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func wrapFailure(code FailureCode, err error) error {
	if err == nil {
		return nil
	}
	if code == FailureCleanup {
		return failureWithCause(FailureCleanup, "cleanup failed", err)
	}
	var cleanup *CleanupFailure
	if errors.As(err, &cleanup) {
		return failureWithCause(FailureCleanup, "cleanup failed", err)
	}
	var domain *Error
	if errors.As(err, &domain) {
		return err
	}
	return failureWithCause(code, "operation failed", err)
}

func errorMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func randomID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate session ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

type ledger struct{ closers []func(context.Context) error }

func (l *ledger) push(closer func(context.Context) error) { l.closers = append(l.closers, closer) }
func (l *ledger) release(ctx context.Context) error {
	for len(l.closers) > 0 {
		i := len(l.closers) - 1
		if err := l.closers[i](ctx); err != nil {
			return err
		}
		l.closers = l.closers[:i]
	}
	return nil
}

type unsupportedRuntime struct{}

func (unsupportedRuntime) Start(context.Context, SessionRef, RuntimeProfile) (RuntimeLease, error) {
	return nil, failure(FailureUnsupported, "no runtime is installed")
}

type noopPlatform struct{}

func (noopPlatform) PrepareTunnel(context.Context, SessionRef) (PlatformLease, error) {
	return noopLease{}, nil
}
func (noopPlatform) ProtectSocket(context.Context, SessionRef, int) error { return nil }
func (noopPlatform) PublishState(context.Context, StateChange)            {}

type noopLease struct{}

func (noopLease) Release(context.Context) error { return nil }
