package log

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"sync/atomic"

	"core/buildinfo"
	"core/diagnostics"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

const logSchema = "dobby.log/v1"
const logSource = "go"
const batchBytes = 32 * 1024
const batchDelay = 100 * time.Millisecond

var minimumLevel = configuredLevel(buildinfo.Configuration, os.Getenv("DOBBY_LOG_LEVEL"))

func configuredLevel(configuration, setting string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(setting)) {
	case "TRACE":
		return slog.LevelDebug - 4
	case "DEBUG":
		return slog.LevelDebug
	case "INFO":
		return slog.LevelInfo
	}
	if configuration == "Release" {
		return slog.LevelInfo
	}
	return slog.LevelDebug - 4
}

// A hang capture is one bounded goroutine snapshot written as an ordinary log
// record, so the retained file budget is unchanged by it.
const (
	HangCaptureEvent    = "hang.capture"
	HangCaptureCategory = "HANG"
)

type logrusToSlogHook struct{}

func (*logrusToSlogHook) Levels() []logrus.Level { return logrus.AllLevels }
func (*logrusToSlogHook) Fire(entry *logrus.Entry) error {
	level := slog.LevelDebug
	switch entry.Level {
	case logrus.PanicLevel, logrus.FatalLevel, logrus.ErrorLevel:
		level = slog.LevelError
	case logrus.WarnLevel:
		level = slog.LevelWarn
	case logrus.InfoLevel:
		level = slog.LevelInfo
	case logrus.DebugLevel:
		level = slog.LevelDebug
	case logrus.TraceLevel:
		level = slog.LevelDebug - 4
	}
	if level < minimumLevel {
		return nil
	}
	arguments := make(map[string]any, len(entry.Data))
	for key, value := range entry.Data {
		arguments[key] = value
	}
	writeEventAt(entry.Time, level, "library.log", "LOGRUS", entry.Message, arguments)
	return nil
}

type Logger struct {
	file         *diagnostics.Writer
	output       *policyWriter
	logger       *slog.Logger
	pending      []pendingEntry
	sharedStderr bool
}

type pendingEntry struct {
	occurredAt time.Time
	level      slog.Level
	event      string
	category   string
	message    string
	arguments  map[string]any
}

var (
	lg     = &Logger{}
	initMu sync.Mutex
	bridge sync.Once
)

func init() {
	bridge.Do(func() {
		logrus.SetOutput(io.Discard)
		logrus.SetLevel(logrus.TraceLevel)
		logrus.AddHook(&logrusToSlogHook{})
	})
}

func (logger *Logger) dumpBuffer() {
	for _, entry := range logger.pending {
		emitAt(logger.logger, entry.occurredAt, entry.level, entry.event, entry.category, entry.message, entry.arguments)
	}
	logger.pending = nil
}

func IsInitialized() bool {
	initMu.Lock()
	defer initMu.Unlock()
	return lg.logger != nil
}

// Close releases the local log file and returns the logger to its buffered
// pre-initialization state.
func Close() error {
	initMu.Lock()
	defer initMu.Unlock()
	var err error
	if lg.file != nil {
		err = errors.Join(lg.output.flush(), lg.file.Close())
	}
	lg.file = nil
	lg.output = nil
	lg.logger = nil
	lg.sharedStderr = false
	return err
}

// Flush writes pending records to their retained generation before a snapshot.
func Flush() error {
	initMu.Lock()
	defer initMu.Unlock()
	if lg.output == nil {
		return nil
	}
	return lg.output.flush()
}

// SetPath creates or reuses the local log file.
func SetPath(path string) error { return setPath(path, false) }

// SetAppenderPath shares a destination with its stderr rotation owner.
func SetAppenderPath(path string) error { return setPath(path, true) }

func setPath(path string, sharedStderr bool) error {
	initMu.Lock()
	defer initMu.Unlock()
	if lg.logger != nil {
		return nil
	}
	var file *diagnostics.Writer
	var err error
	if sharedStderr {
		file, err = diagnostics.OpenAppender(path)
	} else {
		file, err = diagnostics.OpenWriter(path)
	}
	if err != nil {
		return fmt.Errorf("open diagnostic log: %w", err)
	}
	lg.file = file
	lg.sharedStderr = sharedStderr
	lg.output = &policyWriter{writer: file, batch: buildinfo.Configuration == "Release"}
	lg.logger = slog.New(newJSONLineHandler(lg.output))

	lg.dumpBuffer()
	return lg.output.flush()
}

var processOrder atomic.Uint64
var processRun = fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())

// Writers publish a new map under initMu. Buffered events can keep the previous snapshot.
var policyContext map[string]json.RawMessage

const DesktopTunnelPolicyKey = "desktop_tunnel"

// Publish a slow batch on a subsequent event, never through the logger
// from its own writer. Only the latest unreported sample is retained.
type batchTiming struct {
	startedMS, durationUS int64
	count                 int
	failed                bool
}

type policyWriter struct {
	slow     atomic.Pointer[batchTiming]
	writer   *diagnostics.Writer
	batch    bool
	pending  []policyRecord
	size     int
	timer    *time.Timer
	inFlight <-chan error
	writeErr error
}

type policyRecord struct {
	record  []byte
	context map[string]json.RawMessage
}

func (r policyRecord) encode(first bool) ([]byte, error) {
	if !first || len(r.context) == 0 || bytes.Contains(r.record, []byte(`"policy_context":`)) {
		return r.record, nil
	}
	// slog emits a complete JSON line. Preserve the context at record creation.
	if !bytes.HasSuffix(r.record, []byte("}\n")) {
		return nil, fmt.Errorf("structured log record is not a JSON line")
	}
	encodedContext, err := json.Marshal(r.context)
	if err != nil {
		return nil, err
	}
	output := make([]byte, 0, len(r.record)+len(encodedContext)+20)
	output = append(output, r.record[:len(r.record)-2]...)
	output = append(output, `,"policy_context":`...)
	output = append(output, encodedContext...)
	return append(output, '}', '\n'), nil
}

// Write and flush run under initMu. slog can reuse its serialization buffer
// immediately after Write returns.
func (w *policyWriter) Write(record []byte) (int, error) {
	if !w.batch {
		_, err := w.writer.WriteRecord(policyRecord{record, policyContext}.encode)
		if err != nil {
			return 0, err
		}
		return len(record), nil
	}
	w.pending = append(w.pending, policyRecord{bytes.Clone(record), policyContext})
	w.size += len(record)
	if w.size >= batchBytes {
		w.submit()
	} else {
		w.schedule()
	}
	return len(record), nil
}

// initMu protects the queue, not the disk write. Keep one detached batch and
// one accumulating batch. Only a full second batch applies backpressure.
func (w *policyWriter) schedule() {
	if w.timer != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(batchDelay, func() {
		initMu.Lock()
		defer initMu.Unlock()
		if lg.output != w || w.timer != timer {
			return
		}
		w.timer = nil
		w.trySubmit()
	})
	w.timer = timer
}

// A warning requests prompt delivery but must not stall unrelated flows
// behind a busy destination. The existing timer drains a partial batch.
func (w *policyWriter) trySubmit() {
	if len(w.pending) == 0 {
		return
	}
	if w.inFlight != nil {
		select {
		case err := <-w.inFlight:
			w.complete(err)
		default:
			w.schedule()
			return
		}
	}
	w.submit()
}

func (w *policyWriter) complete(err error) {
	w.inFlight = nil
	if w.writeErr == nil {
		w.writeErr = err
	}
}

func (w *policyWriter) wait() {
	if w.inFlight != nil {
		w.complete(<-w.inFlight)
	}
}

func (w *policyWriter) submit() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if len(w.pending) == 0 {
		return
	}
	w.wait()
	pending := w.pending
	w.pending = nil
	w.size = 0
	done := make(chan error, 1)
	w.inFlight = done
	go func() { done <- w.writeBatch(pending) }()
}

// Exports, errors and shutdown still wait for all preceding records.
func (w *policyWriter) flush() error {
	w.submit()
	w.wait()
	err := w.writeErr
	w.writeErr = nil
	return err
}

func (w *policyWriter) writeBatch(pending []policyRecord) error {
	records := make([]func(bool) ([]byte, error), 0, len(pending))
	for _, record := range pending {
		records = append(records, record.encode)
	}
	start := time.Now()
	_, err := w.writer.WriteRecords(records)
	if elapsed := time.Since(start); elapsed >= 10*time.Millisecond {
		w.slow.Store(&batchTiming{start.UnixMilli(), elapsed.Microseconds(), len(records), err != nil})
	}
	if err != nil {
		_, _ = fmt.Fprintf(diagnostics.Stderr, "write structured log batch failed: %v\n", err)
		for _, record := range pending {
			_, _ = diagnostics.Stderr.Write(record.record)
		}
	}
	return err
}

// SetPolicy replaces the accepted policy. A caller retaining a network can carry
// its resolved detail into the new context. Other attempt details expire.
func SetPolicy(digest string, policy any, keepDetails ...string) error {
	encoded, err := scrubJSON(policy)
	if err != nil {
		return err
	}
	encodedDigest, _ := json.Marshal(digest)
	fields := map[string]json.RawMessage{"digest": encodedDigest, "policy": encoded}
	initMu.Lock()
	defer initMu.Unlock()
	for _, key := range keepDetails {
		if detail, ok := policyContext[key]; ok && fields[key] == nil {
			fields[key] = detail
		}
	}
	policyContext = fields
	writeEventLocked(time.Now(), slog.LevelInfo, "log.message", "ROUTING_POLICY", "configuration routing policy accepted", map[string]any{"configuration_digest": digest, "policy_context": fields})
	return nil
}

// SetPolicyDetail retains resolved attempt inputs with the accepted policy.
// Identical resolution is referenced by configuration digest without repeating
// the large context. Rotation always emits the latest complete context again.
func SetPolicyDetail(key string, value any) error {
	detail, err := scrubJSON(value)
	if err != nil {
		return err
	}
	initMu.Lock()
	defer initMu.Unlock()
	if bytes.Equal(policyContext[key], detail) {
		return nil
	}
	retained := make(map[string]json.RawMessage, len(policyContext)+1)
	maps.Copy(retained, policyContext)
	retained[key] = detail
	policyContext = retained
	writeEventLocked(time.Now(), slog.LevelInfo, "log.message", "ROUTING_POLICY", "resolved routing policy updated", map[string]any{"policy_context": retained})
	return nil
}

// Correlation follows the single Go session owner; producers with a specific
// callback identity can override these fields in their event arguments.
type Correlation struct {
	SessionID           string
	Generation          uint64
	ConfigurationDigest string
}

var currentCorrelation atomic.Pointer[Correlation]

func SetCorrelation(value Correlation) { currentCorrelation.Store(&value) }

func write(level slog.Level, category, message string, arguments map[string]any) {
	writeEvent(level, "log.message", category, message, arguments)
}

func writeEvent(level slog.Level, event, category, message string, arguments map[string]any) {
	writeEventAt(time.Now(), level, event, category, message, arguments)
}

func writeEventAt(occurredAt time.Time, level slog.Level, event, category, message string, arguments map[string]any) {
	if level < minimumLevel {
		return
	}
	if occurredAt.IsZero() {
		occurredAt = time.Now()
	}
	requested := time.Now()
	initMu.Lock()
	defer initMu.Unlock()
	waited := time.Since(requested)
	var slow *batchTiming
	if lg.output != nil {
		slow = lg.output.slow.Swap(nil)
	}
	if waited >= 10*time.Millisecond || slow != nil {
		fields := make(map[string]any, len(arguments)+6)
		maps.Copy(fields, arguments)
		fields["log_mutex_wait_us"] = waited.Microseconds()
		fields["log_mutex_request_ms"] = requested.UnixMilli()
		if slow != nil {
			fields["log_batch_start_ms"] = slow.startedMS
			fields["log_batch_write_us"] = slow.durationUS
			fields["log_batch_records"] = slow.count
			fields["log_batch_failed"] = slow.failed
		}
		arguments = fields
	}
	writeEventLocked(occurredAt, level, event, category, message, arguments)
}

func writeEventLocked(occurredAt time.Time, level slog.Level, event, category, message string, arguments map[string]any) {
	if lg.logger == nil {
		if level >= slog.LevelError {
			emitAt(slog.New(newJSONLineHandler(io.Discard)), occurredAt, level, event, category, message, arguments)
		}
		lg.pending = append(lg.pending, pendingEntry{
			occurredAt: occurredAt, level: level, event: event, category: category,
			message: message, arguments: cloneArguments(arguments),
		})
		return
	}
	emitAt(lg.logger, occurredAt, level, event, category, message, arguments)
}

func cloneArguments(arguments map[string]any) map[string]any {
	if arguments == nil {
		return nil
	}
	cloned := make(map[string]any, len(arguments))
	for key, value := range arguments {
		cloned[key] = value
	}
	return cloned
}

func emitAt(logger *slog.Logger, occurredAt time.Time, level slog.Level, event, category, message string, arguments map[string]any) {
	message = diagnostics.RedactText(message)
	arguments = redactArguments(arguments)
	ctx := context.Background()
	if !logger.Enabled(ctx, level) {
		return
	}
	attrs := make([]slog.Attr, 0, 8+len(arguments))
	attrs = append(attrs,
		slog.String("schema", logSchema),
		slog.String("source", logSource),
		slog.String("event", event),
		slog.String("category", category),
		slog.Int("process_id", os.Getpid()),
		slog.String("run_id", processRun),
		slog.Uint64("process_sequence", processOrder.Add(1)),
		slog.Any("build", buildinfo.Fields()),
	)
	if identity := currentCorrelation.Load(); identity != nil {
		for key, value := range map[string]any{"session_id": identity.SessionID, "generation": identity.Generation, "configuration_digest": identity.ConfigurationDigest} {
			if _, explicit := arguments[key]; !explicit {
				attrs = append(attrs, slog.Any(key, value))
			}
		}
	}
	keys := make([]string, 0, len(arguments))
	for key := range arguments {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		attrs = append(attrs, slog.Any(key, arguments[key]))
	}
	record := slog.NewRecord(occurredAt, level, fmt.Sprintf("[%s] %s", category, message), 0)
	record.AddAttrs(attrs...)
	if level >= slog.LevelError && !lg.sharedStderr {
		if err := newJSONLineHandler(diagnostics.Stderr).Handle(ctx, record.Clone()); err != nil {
			_, _ = fmt.Fprintf(diagnostics.Stderr, "mirror structured error failed: %v\n", err)
		}
	}
	if err := logger.Handler().Handle(ctx, record); err != nil {
		_, _ = fmt.Fprintf(diagnostics.Stderr, "write structured log failed: %v; ", err)
		fallback := slog.NewTextHandler(diagnostics.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug - 4})
		if fallbackErr := fallback.Handle(ctx, record.Clone()); fallbackErr != nil {
			_, _ = fmt.Fprintf(diagnostics.Stderr, "write fallback log failed: %v; event=%q category=%q message=%q arguments=%v\n",
				fallbackErr, event, category, message, arguments)
		}
	}
	if level >= slog.LevelWarn && lg.output != nil {
		// The packet relay logs warnings inline. Keep application warnings
		// (notably blocked-stop and hang captures) and all errors synchronous.
		if level == slog.LevelWarn && event == "library.log" && category == "TUN2SOCKS" {
			lg.output.trySubmit()
		} else {
			_ = lg.output.flush()
		}
	}
}

func Info(category, message string, arguments map[string]any) {
	write(slog.LevelInfo, category, message, arguments)
}
func Debug(category, message string, arguments map[string]any) {
	write(slog.LevelDebug, category, message, arguments)
}
func Warn(category, message string, arguments map[string]any) {
	write(slog.LevelWarn, category, message, arguments)
}
func Error(category, message string, arguments map[string]any) {
	write(slog.LevelError, category, message, arguments)
}
func Infof(category, format string, args ...any) { Info(category, fmt.Sprintf(format, args...), nil) }
func Debugf(category, format string, args ...any) {
	if minimumLevel <= slog.LevelDebug {
		Debug(category, fmt.Sprintf(format, args...), nil)
	}
}
func Warnf(category, format string, args ...any)  { Warn(category, fmt.Sprintf(format, args...), nil) }
func Errorf(category, format string, args ...any) { Error(category, fmt.Sprintf(format, args...), nil) }

func newJSONLineHandler(writer io.Writer) slog.Handler {
	return slog.NewJSONHandler(writer, &slog.HandlerOptions{
		Level: slog.LevelDebug - 4,
		ReplaceAttr: func(_ []string, attribute slog.Attr) slog.Attr {
			switch attribute.Key {
			case slog.TimeKey:
				attribute.Key = "timestamp"
				if timestamp, ok := attribute.Value.Any().(time.Time); ok {
					attribute.Value = slog.StringValue(timestamp.UTC().Format(time.RFC3339Nano))
				}
			case slog.MessageKey:
				attribute.Key = "message"
			case slog.LevelKey:
				if attribute.Value.String() == "DEBUG-4" {
					attribute.Value = slog.StringValue("TRACE")
				}
			}
			return attribute
		},
	})
}

// StageBegin emits one lifecycle stage begin record into the process's retained
// log at the ordinary level, so a shipped build keeps the entered stage and can
// still be read during a blocked stop. The returned end writer closes the stage
// with its result and monotonic elapsed milliseconds.
func StageBegin(operation, stage, attemptID string) (end func(result string)) {
	if attemptID == "" {
		attemptID = diagnostics.CurrentAttemptID()
	}
	role := diagnostics.Role()
	started := time.Now()
	writeStageRecord(slog.LevelInfo, operation, stage, attemptID, role, "begin", "", nil)
	return func(result string) {
		elapsed := time.Since(started).Milliseconds()
		writeStageRecord(slog.LevelInfo, operation, stage, attemptID, role, "end", result, &elapsed)
	}
}

// StageMark records one lifecycle stage event that has no begin/end pair.
func StageMark(operation, stage, attemptID, result string) {
	if attemptID == "" {
		attemptID = diagnostics.CurrentAttemptID()
	}
	role := diagnostics.Role()
	writeStageRecord(slog.LevelInfo, operation, stage, attemptID, role, "mark", result, nil)
}

// HangCapture writes one bounded goroutine capture as an ordinary log record.
// A failed capture keeps its text so an export can tell it from an absent one.
func HangCapture(truncated bool, captureErr error, stacks []byte) {
	arguments := map[string]any{
		"dump_truncated": truncated,
		"stack":          string(stacks),
	}
	if captureErr != nil {
		arguments["capture_error"] = captureErr.Error()
	} else {
		arguments["capture_error"] = ""
	}
	writeEvent(slog.LevelWarn, HangCaptureEvent, HangCaptureCategory, "hang capture", arguments)
}

func writeStageRecord(level slog.Level, operation, stage, attemptID, role, phase, result string, elapsed *int64) {
	arguments := map[string]any{
		"attempt_id": attemptID, "operation": operation, "stage": stage,
		"role": role, "phase": phase,
	}
	if result != "" {
		arguments["result"] = result
	}
	if elapsed != nil {
		arguments["elapsed_ms"] = *elapsed
	}
	writeEvent(level, diagnostics.TimelineEvent, diagnostics.TimelineCategory,
		fmt.Sprintf("stage %s %s", operation, stage), arguments)
}
