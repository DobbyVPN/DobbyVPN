// Package mobilebinding exposes the session API through gomobile-safe values.
//
// It serializes public state DTOs and complete failure messages. Configuration
// bytes are accepted at the edge and never returned on a successful result.
package mobilebinding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"

	"core/log"
	"core/sessionapi"
	"core/sessionapi/wire"
)

const snapshotMethod = "Snapshot"

// PlatformCallbacks is implemented by the Android service or iOS extension
// shell. PublishState synchronizes native tunnel lifecycle state; UI clients
// independently read Snapshot as the authoritative state. Every callback
// carries the owner and generation so a delayed platform result cannot affect
// another connection attempt.
// AcquireTunnel must return a fresh duplicated descriptor owned by Go. Go
// closes that descriptor before ReleaseTunnel; a failed release prevents Go
// from reporting cleanup as complete.
type PlatformCallbacks interface {
	AcquireTunnel(sessionID string, generation int64, dnsServersJSON string) string
	ReleaseTunnel(sessionID string, generation int64, fd int32, timeoutMillis int64) string
	ProtectSocket(sessionID string, generation int64, fd int32) bool
	PublishState(sessionID string, generation int64, state string, failureCode string)
}

// SourceCallbacks is used by iOS, whose provider cannot write the app's URL
// file directly. Android and desktop use the shared Go file store.
type SourceCallbacks interface {
	LoadSourceURL() string
	SaveSourceURL(value string) bool
	ClearSourceURL() bool
}

type managerAPI interface {
	Configure(context.Context, string, uint64, []byte) (sessionapi.ConfigureResult, error)
	Start(context.Context, string, uint64, sessionapi.StartTarget) (sessionapi.StartResult, error)
	Stop(context.Context, string, uint64) (sessionapi.StopResult, error)
	StopActivation(context.Context, string, uint64, uint64) (sessionapi.StopResult, error)
	StopActivationForCleanup(context.Context, string, uint64, uint64) (sessionapi.StopResult, error)
	Snapshot(context.Context, string) (sessionapi.SnapshotResult, error)
	PrepareLogUpload(context.Context, string, string, int64) (sessionapi.LogUploadPreparation, error)
	NetworkEvent(context.Context, string, string) error
}

// Binding is a thin synchronous JSON boundary over one process manager.
type Binding struct {
	manager  managerAPI
	platform platformControl //nolint:unused // Used by the android/ios platform adapter build.
}

// platformControl keeps native adapter mechanics out of the public binding
// surface while allowing mobile-tag files to install their one process bridge.
//
//nolint:unused // Implementations and calls are compiled only for android/ios.
type platformControl interface {
	setCallbacks(PlatformCallbacks)
	protectActive(int32) bool
}

// NewForDesktop wraps the process-owned manager used by the desktop Go backend.
func NewForDesktop(manager *sessionapi.Manager) *Binding {
	return &Binding{manager: manager}
}

// NetworkEvent forwards a wake or network-path change to the owning session.
func (b *Binding) NetworkEvent(ctx context.Context, sessionID, reason string) error {
	return b.manager.NetworkEvent(ctx, sessionID, reason)
}

// DesktopNetworkEvent forwards the debounced health update after the watcher
// has already invalidated subscription refresh work tied to its old path.
func (b *Binding) DesktopNetworkEvent(reason string) error {
	owner, ok := b.manager.(interface{ DesktopNetworkEvent(string) error })
	if !ok {
		return &sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "desktop network event owner is unavailable"}
	}
	return owner.DesktopNetworkEvent(reason)
}

// StopAndWait is reserved for OS lifecycle callbacks.
func (b *Binding) StopAndWait(ctx context.Context) error {
	defer func() { _ = log.Flush() }()
	owner, ok := b.manager.(interface{ StopAndWait(context.Context) error })
	if !ok {
		return &sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "shutdown owner is unavailable"}
	}
	return owner.StopAndWait(ctx)
}

// StopAndWaitWithOperation records one iOS provider lifecycle operation without
// altering the owner or its cleanup error.
func (b *Binding) StopAndWaitWithOperation(ctx context.Context, operationID string) error {
	defer func() { _ = log.Flush() }()
	fields := map[string]any{"operation_id": operationID, "method": "StopAndWait"}
	started := time.Now()
	log.Info("SESSION", "mobile operation entered", fields)
	err := b.StopAndWait(ctx)
	fields["elapsed_ms"] = time.Since(started).Milliseconds()
	if err != nil {
		fields["error"] = err.Error()
		log.Error("SESSION", "mobile operation failed", fields)
	} else {
		log.Info("SESSION", "mobile operation completed", fields)
	}
	return err
}

func (b *Binding) Resume() error {
	owner, ok := b.manager.(interface{ Resume() error })
	if !ok {
		return &sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "session owner is unavailable"}
	}
	return owner.Resume()
}

// Restore is used only by the OS service/provider lifecycle.
func (b *Binding) Restore(onlyPreviouslyEnabled bool) string {
	owner, ok := b.manager.(interface {
		Restore(context.Context, bool) (sessionapi.StartResult, error)
	})
	if !ok {
		return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "automatic startup owner is unavailable"})
	}
	result, err := owner.Restore(context.Background(), onlyPreviouslyEnabled)
	if err != nil {
		return failed(err)
	}
	return success(wire.Generation{Generation: result.Generation, Sequence: result.Sequence, ActivationID: result.ActivationID})
}

// RestoreAndroid is Android's system-service entry and admits Disconnect while loading.
func (b *Binding) RestoreAndroid(onlyPreviouslyEnabled bool) string {
	owner, ok := b.manager.(interface {
		RestoreAndroid(context.Context, bool) (sessionapi.StartResult, error)
	})
	if !ok {
		return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "Android restore owner is unavailable"})
	}
	result, err := owner.RestoreAndroid(context.Background(), onlyPreviouslyEnabled)
	if err != nil {
		return failed(err)
	}
	return success(wire.Generation{Generation: result.Generation, Sequence: result.Sequence, ActivationID: result.ActivationID})
}

// PreparePackageRestore reserves a conditional restore before Android starts its service.
func (b *Binding) PreparePackageRestore() string {
	owner, ok := b.manager.(interface {
		PreparePackageRestore(context.Context) (sessionapi.StartResult, error)
	})
	if !ok {
		return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "package restore owner is unavailable"})
	}
	result, err := owner.PreparePackageRestore(context.Background())
	if err != nil {
		return failed(err)
	}
	return success(wire.Generation{Generation: result.Generation, Sequence: result.Sequence})
}

// RestorePackageUpdate completes the reservation with Android's start decision.
func (b *Binding) RestorePackageUpdate(generation uint64, ready bool) string {
	owner, ok := b.manager.(interface {
		RestorePackageUpdate(context.Context, uint64, bool) (sessionapi.StartResult, error)
	})
	if !ok {
		return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "package restore owner is unavailable"})
	}
	result, err := owner.RestorePackageUpdate(context.Background(), generation, ready)
	if err != nil {
		return failed(err)
	}
	return success(wire.Generation{Generation: result.Generation, Sequence: result.Sequence, ActivationID: result.ActivationID})
}

// PrepareServiceRestore is used only by the desktop service at startup. It
// fixes the user-intent epoch now and returns the bounded-retry restore to run
// once the control channel is serving.
func (b *Binding) PrepareServiceRestore() func(context.Context) error {
	owner, ok := b.manager.(interface {
		PrepareRestoreAtServiceStart() func(context.Context) error
	})
	if !ok {
		return func(context.Context) error {
			return &sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "automatic startup owner is unavailable"}
		}
	}
	return owner.PrepareRestoreAtServiceStart()
}

func (b *Binding) AttachSourceStore() {
	manager, ok := b.manager.(interface {
		AttachSourceStore(context.Context, sessionapi.SourceStore) error
	})
	store, storeOK := b.platform.(sessionapi.SourceStore)
	if ok && storeOK {
		_ = manager.AttachSourceStore(context.Background(), store)
	}
}

func (b *Binding) AttachFileSourceStore(path string) error {
	if path == "" {
		return &sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "saved source path is empty"}
	}
	manager, ok := b.manager.(interface {
		AttachSourceStore(context.Context, sessionapi.SourceStore) error
	})
	if !ok {
		return &sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "source storage is unavailable"}
	}
	return manager.AttachSourceStore(context.Background(), sessionapi.FileSourceStore{Path: path})
}

func success(value interface{}) string { return encode(wire.Response[any]{OK: true, Result: value}) }
func failed(err error) string {
	return encode(wire.Response[any]{OK: false, Error: failureDTO(err)})
}

func failureDTO(err error) *wire.Failure {
	message := err.Error()
	var domain *sessionapi.Error
	var reason string
	if errors.As(err, &domain) {
		message, reason = domain.Message, domain.Reason
		if domain.Cause != nil {
			message += ": " + domain.Cause.Error()
		}
	}
	return &wire.Failure{Code: string(sessionapi.CodeOf(err)), Message: message, Reason: reason}
}
func encode(value interface{}) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// Configure replaces accepted configuration only if the inspected snapshot is
// still current. The result identifies the new snapshot revision.
func (b *Binding) Configure(sessionID string, expectedSequence int64, rawConfig []byte) string {
	return b.ConfigureContext(context.Background(), sessionID, expectedSequence, rawConfig)
}

func (b *Binding) ConfigureContext(ctx context.Context, sessionID string, expectedSequence int64, rawConfig []byte) string {
	return b.configureContext(ctx, sessionID, expectedSequence, rawConfig, false)
}

func (b *Binding) ConfigureSubscription(sessionID string, expectedSequence int64, rawConfig []byte) string {
	return b.configureContext(context.Background(), sessionID, expectedSequence, rawConfig, true)
}

func (b *Binding) configureContext(ctx context.Context, sessionID string, expectedSequence int64, rawConfig []byte, manual bool) string {
	sequence, err := nonNegative(expectedSequence, "configuration sequence")
	if err != nil {
		return failed(err)
	}
	configure := b.manager.Configure
	if manual {
		owner, ok := b.manager.(interface {
			ConfigureSubscription(context.Context, string, uint64, []byte) (sessionapi.ConfigureResult, error)
		})
		if !ok {
			return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "subscription refresh is unavailable"})
		}
		configure = owner.ConfigureSubscription
	}
	result, err := b.runSubscriptionAttempt(ctx, sessionID, func() (sessionapi.ConfigureResult, error) {
		return configure(ctx, sessionID, sequence, append([]byte(nil), rawConfig...))
	})
	if err != nil {
		return failed(err)
	}
	return success(wire.ConfigurationFrom(result))
}

func (b *Binding) BeginSubscriptionOperation(sessionID string, operation int64) bool {
	owner, ok := b.manager.(interface{ BeginSubscriptionOperation(string, int64) bool })
	return ok && owner.BeginSubscriptionOperation(sessionID, operation)
}

func (b *Binding) EndSubscriptionOperation(sessionID string, operation int64) {
	if owner, ok := b.manager.(interface{ EndSubscriptionOperation(string, int64) }); ok {
		owner.EndSubscriptionOperation(sessionID, operation)
	}
}

func (b *Binding) ConfigureSubscriptionForOperation(sessionID string, sequence, operation int64, source []byte) string {
	ctx := sessionapi.WithSubscriptionOperation(context.Background(), operation)
	return b.configureContext(ctx, sessionID, sequence, source, true)
}

func (b *Binding) RefreshSubscriptionForOperation(sessionID string, sequence, operation int64, digest string) string {
	ctx := sessionapi.WithSubscriptionOperation(context.Background(), operation)
	return b.refreshSubscription(ctx, sessionID, sequence, digest)
}

func (b *Binding) SubscriptionPathRevision() int64 {
	if owner, ok := b.manager.(interface{ SubscriptionPathRevision() int64 }); ok {
		return owner.SubscriptionPathRevision()
	}
	return -1
}

func (b *Binding) SubscriptionPathChanged() {
	if owner, ok := b.manager.(interface{ SubscriptionPathChanged() }); ok {
		owner.SubscriptionPathChanged()
	}
}

// RefreshSubscription uses the accepted URL without resending it across the bridge.
func (b *Binding) RefreshSubscription(sessionID string, expectedSequence int64, digest string) string {
	return b.refreshSubscription(context.Background(), sessionID, expectedSequence, digest)
}

func (b *Binding) refreshSubscription(ctx context.Context, sessionID string, expectedSequence int64, digest string) string {
	sequence, err := nonNegative(expectedSequence, "configuration sequence")
	if err != nil {
		return failed(err)
	}
	owner, ok := b.manager.(interface {
		RefreshSubscription(context.Context, string, uint64, string) (sessionapi.ConfigureResult, error)
	})
	if !ok {
		return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "subscription refresh is unavailable"})
	}
	result, err := b.runSubscriptionAttempt(ctx, sessionID, func() (sessionapi.ConfigureResult, error) {
		return owner.RefreshSubscription(ctx, sessionID, sequence, digest)
	})
	if err != nil {
		return failed(err)
	}
	return success(wire.ConfigurationFrom(result))
}

// ConfigureSavedSource defers a passive Activity load when an update restore owns the session.
func (b *Binding) ConfigureSavedSource(sessionID string, expectedSequence int64, rawConfig []byte) string {
	sequence, err := nonNegative(expectedSequence, "configuration sequence")
	if err != nil {
		return failed(err)
	}
	owner, ok := b.manager.(interface {
		ConfigureSavedSource(context.Context, string, uint64, []byte) (sessionapi.ConfigureResult, error)
	})
	if !ok {
		return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "saved source owner is unavailable"})
	}
	result, err := owner.ConfigureSavedSource(context.Background(), sessionID, sequence, rawConfig)
	if errors.Is(err, sessionapi.ErrSavedSourceDeferred) {
		return success(map[string]bool{"deferred": true})
	}
	if err != nil {
		return failed(err)
	}
	return success(wire.ConfigurationFrom(result))
}

// ParseImportLink exposes pure import interpretation without requiring a session.
func ParseImportLink(value string) string {
	result, err := sessionapi.ParseImportLink(value)
	if err != nil {
		return failed(err)
	}
	return success(result)
}

// InspectAcceptedConfiguration reads presentation inventory without creating a manager.
func InspectAcceptedConfiguration(record string) string {
	var raw []byte
	if record != "" {
		raw = []byte(record)
	}
	result, err := sessionapi.InspectAcceptedConfiguration(raw)
	if err != nil {
		return failed(err)
	}
	return success(wire.SavedInventoryFrom(result))
}

// Start starts an attempt only if the inspected snapshot is still current.
func (b *Binding) Start(sessionID string, expectedSequence int64, mode string, index int32) string {
	return b.StartContext(context.Background(), sessionID, expectedSequence, mode, index)
}

func (b *Binding) StartContext(ctx context.Context, sessionID string, expectedSequence int64, mode string, index int32) string {
	return b.startContext(ctx, sessionID, expectedSequence, mode, index, false, "")
}

// StartSelection requests a native profile switch, fenced to the loaded inventory.
func (b *Binding) StartSelection(sessionID string, expectedSequence int64, mode string, index int32, digest string, replaceCurrent bool) string {
	return b.startContext(context.Background(), sessionID, expectedSequence, mode, index, replaceCurrent, digest)
}

func (b *Binding) startContext(ctx context.Context, sessionID string, expectedSequence int64, mode string, index int32, replaceCurrent bool, digest string) string {
	sequence, err := nonNegative(expectedSequence, "start sequence")
	if err != nil {
		return failed(err)
	}
	if index < 0 && mode != string(sessionapi.AutoSelect) {
		return failed(&sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "profile index must be non-negative"})
	}
	result, err := b.manager.Start(ctx, sessionID, sequence, sessionapi.StartTarget{
		Mode: sessionapi.StartMode(mode), Index: int(index), ReplaceCurrent: replaceCurrent, Digest: digest,
	})
	if err != nil {
		return failed(err)
	}
	return success(wire.Generation{Generation: result.Generation, Sequence: result.Sequence, ActivationID: result.ActivationID})
}

// Stop stops only the requested generation. Repeating a completed stop is
// harmless according to the manager contract.
func (b *Binding) Stop(sessionID string, generation int64) string {
	return b.StopContext(context.Background(), sessionID, generation)
}

func (b *Binding) StopContext(ctx context.Context, sessionID string, generation int64) string {
	if generation <= 0 {
		return failed(&sessionapi.Error{Code: sessionapi.FailureStaleGeneration, Message: "generation must be positive"})
	}
	result, err := b.manager.Stop(ctx, sessionID, uint64(generation))
	if err != nil {
		return failed(err)
	}
	return success(wire.Generation{Generation: result.Generation, Sequence: result.Sequence})
}

// StopActivation stops the captured native activation without narrowing its unsigned identity.
func (b *Binding) StopActivation(sessionID string, generation int64, activationID string) string {
	return b.stopActivationTokenContext(context.Background(), sessionID, generation, activationID, true)
}

func (b *Binding) stopActivationTokenContext(ctx context.Context, sessionID string, generation int64, activationID string, acknowledgeFailure bool) string {
	id, err := strconv.ParseUint(activationID, 10, 64)
	if err != nil || id == 0 {
		return failed(&sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "activation_id must be positive"})
	}
	return b.stopActivationContext(ctx, sessionID, generation, id, acknowledgeFailure)
}

func (b *Binding) stopOptionalActivationContext(ctx context.Context, sessionID string, generation int64, activationID json.RawMessage, acknowledgeFailure bool) string {
	if raw := bytes.TrimSpace(activationID); len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		return b.stopActivationTokenContext(ctx, sessionID, generation, string(raw), acknowledgeFailure)
	}
	if !acknowledgeFailure {
		return b.stopActivationContext(ctx, sessionID, generation, 0, false)
	}
	return b.StopContext(ctx, sessionID, generation)
}

func (b *Binding) stopActivationContext(ctx context.Context, sessionID string, generation int64, activationID uint64, acknowledgeFailure bool) string {
	if generation <= 0 {
		return failed(&sessionapi.Error{Code: sessionapi.FailureStaleGeneration, Message: "generation must be positive"})
	}
	var result sessionapi.StopResult
	var err error
	if acknowledgeFailure {
		result, err = b.manager.StopActivation(ctx, sessionID, uint64(generation), activationID)
	} else {
		result, err = b.manager.StopActivationForCleanup(ctx, sessionID, uint64(generation), activationID)
	}
	if err != nil {
		return failed(err)
	}
	return success(wire.Generation{Generation: result.Generation, Sequence: result.Sequence})
}

// PrepareLogUpload returns fenced, immutable parameters for a native upload.
func (b *Binding) PrepareLogUpload(sessionID, digest string, archiveBytes int64) string {
	result, err := b.manager.PrepareLogUpload(context.Background(), sessionID, digest, archiveBytes)
	if err != nil {
		return failed(err)
	}
	return success(result)
}

// Snapshot attaches to the process-owned session when sessionID is empty.
func (b *Binding) Snapshot(sessionID string) string {
	return b.SnapshotContext(context.Background(), sessionID)
}

func (b *Binding) SnapshotContext(ctx context.Context, sessionID string) string {
	result, err := b.manager.Snapshot(ctx, sessionID)
	if err != nil {
		return failed(err)
	}
	_, tracked := b.manager.(subscriptionAttemptOwner)
	return success(struct {
		wire.Snapshot
		SubscriptionAttemptStatus bool `json:"subscription_attempt_status,omitempty"`
	}{Snapshot: wire.SnapshotFrom(result), SubscriptionAttemptStatus: tracked})
}

// CallJSON is the shared desktop/iOS command dispatcher. Android's gomobile
// methods continue to use the same typed methods and DTO conversions above.
func (b *Binding) CallJSON(ctx context.Context, method string, params json.RawMessage) string {
	return b.CallJSONWithConfiguration(ctx, method, params, nil, false)
}

// CallJSONWithOperation attaches the provider's operation identity to this
// invocation only; command parameters and responses retain their existing shape.
func (b *Binding) CallJSONWithOperation(ctx context.Context, operationID, method string, params json.RawMessage, rawConfiguration []byte, hasConfiguration bool) string {
	fields := map[string]any{"operation_id": operationID, "method": method}
	var identity struct {
		SessionID  string `json:"session_id"`
		Generation *int64 `json:"generation"`
	}
	if json.Unmarshal(params, &identity) == nil {
		if identity.SessionID != "" {
			fields["requested_session_id"] = identity.SessionID
		}
		if identity.Generation != nil {
			fields["requested_generation"] = *identity.Generation
		}
	}
	started := time.Now()
	if method != snapshotMethod {
		log.Info("SESSION", "mobile operation entered", fields)
	}
	response := b.CallJSONWithConfiguration(ctx, method, params, rawConfiguration, hasConfiguration)
	fields["elapsed_ms"] = time.Since(started).Milliseconds()
	var outcome struct {
		OK    bool          `json:"ok"`
		Error *wire.Failure `json:"error"`
	}
	err := json.Unmarshal([]byte(response), &outcome)
	switch {
	case err != nil:
		fields["error"] = err.Error()
		log.Error("SESSION", "mobile operation failed", fields)
	case outcome.Error != nil:
		fields["error"] = outcome.Error.Message
		fields["error_code"] = outcome.Error.Code
		log.Error("SESSION", "mobile operation failed", fields)
	case !outcome.OK:
		fields["error"] = "command returned failure without details"
		log.Error("SESSION", "mobile operation failed", fields)
	case method != snapshotMethod:
		log.Info("SESSION", "mobile operation completed", fields)
	}
	return response
}

func requireParameterEOF(decoder *json.Decoder) error {
	err := decoder.Decode(&struct{}{})
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("unexpected data after command parameters")
	}
	return err
}

// CallJSONWithConfiguration dispatches the same method/params request used by
// desktop control. iOS supplies configuration bytes separately because its
// NetworkExtension message channel must not carry profile secrets. The
// request parameters remain the shared JSON command; iOS supplies a changed
// Configure source through the platform-owned secret mailbox.
func (b *Binding) CallJSONWithConfiguration(
	ctx context.Context,
	method string,
	params json.RawMessage,
	rawConfiguration []byte,
	hasConfiguration bool,
) string {
	value, decodeErr := decodeConfigurationCommand(params)
	if decodeErr != nil {
		return failed(&sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "command parameters are invalid", Cause: decodeErr})
	}
	if response, handled := b.subscriptionAttemptCommand(method, value); handled {
		return response
	}
	switch method {
	case "ParseImportLink":
		return ParseImportLink(value.Link)
	case "FlushDiagnostics":
		if err := log.Flush(); err != nil {
			return failed(&sessionapi.Error{Code: sessionapi.FailureInternal, Message: "could not flush diagnostics", Cause: err})
		}
		return success(struct{}{})
	case "PrepareLogUpload":
		result, err := b.manager.PrepareLogUpload(ctx, value.SessionID, value.Digest, value.ArchiveBytes)
		if err != nil {
			return failed(err)
		}
		return success(result)
	case snapshotMethod:
		return b.SnapshotContext(ctx, value.SessionID)
	case "RefreshSubscription":
		if hasConfiguration || value.Source != nil {
			return failed(&sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "refresh uses the accepted subscription"})
		}
		return b.refreshSubscription(withSubscriptionAttempt(ctx, value.SubscriptionAttemptID), value.SessionID, value.ExpectedSequence, value.Digest)
	case "Configure":
		return b.configureContext(withSubscriptionAttempt(ctx, value.SubscriptionAttemptID), value.SessionID, value.ExpectedSequence,
			configurationBytes(value.Source, rawConfiguration, hasConfiguration), value.ManualRefresh)
	case "Start":
		if hasConfiguration || value.Source != nil {
			return failed(&sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "configure the session before starting"})
		}
		return b.startContext(ctx, value.SessionID, value.ExpectedSequence, value.Mode, value.Index, value.ReplaceCurrent, value.Digest)
	case "Stop":
		acknowledgeFailure := value.AcknowledgeFailure == nil || *value.AcknowledgeFailure
		return b.stopOptionalActivationContext(ctx, value.SessionID, value.Generation, value.ActivationID, acknowledgeFailure)
	case "NetworkEvent":
		if err := b.NetworkEvent(ctx, value.SessionID, value.Reason); err != nil {
			return failed(err)
		}
		return success(struct{}{})
	default:
		return failed(&sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "unknown command"})
	}
}

func configurationBytes(source *string, raw []byte, hasConfiguration bool) []byte {
	if hasConfiguration {
		return raw
	}
	if source != nil {
		return []byte(*source)
	}
	return nil
}

type configurationCommandParams struct {
	SubscriptionAttemptID string          `json:"subscription_attempt_id"`
	SessionID             string          `json:"session_id"`
	Link                  string          `json:"link"`
	ExpectedSequence      int64           `json:"expected_sequence"`
	ManualRefresh         bool            `json:"manual_refresh"`
	Generation            int64           `json:"generation"`
	ActivationID          json.RawMessage `json:"activation_id"`
	AcknowledgeFailure    *bool           `json:"acknowledge_failure"`
	Source                *string         `json:"source"`
	Mode                  string          `json:"mode"`
	Index                 int32           `json:"index"`
	ReplaceCurrent        bool            `json:"replace_current"`
	Digest                string          `json:"digest"`
	Reason                string          `json:"reason"`
	ArchiveBytes          int64           `json:"archive_bytes"`
}

func decodeConfigurationCommand(params json.RawMessage) (configurationCommandParams, error) {
	var value configurationCommandParams
	if len(params) == 0 {
		return value, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(params))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, err
	}
	return value, requireParameterEOF(decoder)
}

func nonNegative(value int64, name string) (uint64, error) {
	if value < 0 {
		return 0, &sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: name + " must be non-negative"}
	}
	return uint64(value), nil
}
