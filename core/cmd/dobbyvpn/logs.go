package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"core/buildinfo"
	"core/clientserver/controljson"
	"core/diagnostics"
	"core/errtree"
	applicationlog "core/log"
	"core/sessionapi"

	"github.com/google/uuid"
)

const (
	logsUploadCommand = "upload"
	logErrorField     = "error"
	reasonTimeout     = "timeout"
)

const windowsPlatform = "windows"
const darwinPlatform = "darwin"

func cliLogPath() (string, error) {
	if path := os.Getenv("DOBBY_CLI_LOG_PATH"); path != "" {
		return filepath.Abs(path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case darwinPlatform:
		return filepath.Join(home, "Library", "Logs", "DobbyVPN", "ui_diagnostics.jsonl"), nil
	case windowsPlatform:
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "DobbyVPN", "Logs", "ui_diagnostics.jsonl"), nil
	default:
		return applicationLogPath(home), nil
	}
}

func diagnosticPaths() ([]string, error) {
	backend := os.Getenv("DOBBY_LOG_PATH")
	if backend == "" {
		switch runtime.GOOS {
		case windowsPlatform:
			backend = filepath.Join(os.Getenv("ProgramData"), "DobbyVPN", "Logs", "backend.jsonl")
		case darwinPlatform:
			backend = "/Library/Logs/DobbyVPN/backend.jsonl"
		default:
			backend = "/var/log/dobbyvpn/backend.jsonl"
		}
	}
	paths := make([]string, 0, 3)
	// Raw backend stderr is retained beside the structured log where the
	// capturing producer has not folded it into the log itself.
	paths = append(paths, backend, backend+".stderr")
	cli, err := cliLogPath()
	if err != nil {
		return nil, err
	}
	paths = append(paths, cli)
	return paths, nil
}

func logsArgsError(args []string) string {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--follow" || args[0] == "clear" || args[0] == logsUploadCommand)) ||
		(len(args) == 2 && args[0] == "export") {
		return ""
	}
	return "logs accepts --follow, export <new-file.gz>, upload, or clear"
}

func runLogs(args []string) int {
	return runLogsWithUpload(args, uploadDiagnostics)
}

func runLogsWithUpload(args []string, upload func(context.Context, controljson.Client, []string) error) int {
	if message := logsArgsError(args); message != "" {
		return usage(message)
	}
	client := dialService()
	if len(args) == 1 && args[0] == "clear" {
		return clearApplicationLog(client)
	}
	if len(args) == 1 && args[0] == logsUploadCommand {
		paths, err := diagnosticPaths()
		if err != nil {
			return reportLogUploadError(uploadPrepare, err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := upload(ctx, client, paths); err != nil {
			return reportLogUploadError(uploadPrepare, err)
		}
		return exitOK
	}
	follow := len(args) == 1 && args[0] == "--follow"
	export := len(args) == 2 && args[0] == "export"
	paths, err := diagnosticPaths()
	if err != nil {
		return reportFailure(err)
	}
	if export {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		flushServiceDiagnostics(client)
		if err := exportDiagnostics(ctx, client, args[1], paths); err != nil {
			return reportLogsFailure(err, paths[0])
		}
		fmt.Println(args[1])
		return exitOK
	}
	if path, err := cliLogPath(); err == nil {
		if data, err := os.ReadFile(path + ".upload"); err == nil {
			var saved struct {
				Reference string `json:"reference"`
			}
			if json.Unmarshal(data, &saved) == nil && saved.Reference != "" {
				fmt.Printf("Latest uploaded logs: %s\n", saved.Reference)
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := streamDiagnostics(ctx, client, os.Stdout, paths, follow); err != nil {
		return reportLogsFailure(err, paths[0])
	}
	return exitOK
}

// serviceLogPaths names the service-owned log files a permission denial may
// concern, keyed by the path form the capture errors carry.
func serviceLogPaths(backend string) (paths map[string]bool, absolute string) {
	absolute, err := filepath.Abs(backend)
	if err != nil {
		return nil, ""
	}
	stderr := absolute + ".stderr"
	return map[string]bool{
		absolute:                              true,
		absolute + ".lock":                    true,
		absolute + diagnostics.PreviousSuffix: true,
		stderr:                                true,
		stderr + ".lock":                      true,
		stderr + diagnostics.PreviousSuffix:   true,
	}, absolute
}

func permissionHint(err error, backend string) string {
	set, absolute := serviceLogPaths(backend)
	if set == nil {
		return ""
	}
	if deniedPath(err, set) {
		return fmt.Sprintf("dobby-cli: the service log %s is readable only by root; run this command with sudo", absolute)
	}
	return ""
}

// deniedPath reports whether any joined error is a permission denial on one of paths.
func deniedPath(err error, paths map[string]bool) bool {
	return errtree.Any(err, func(node error) bool {
		pathErr, ok := node.(*fs.PathError) //nolint:errorlint // every node is inspected; errors.As would rescan subtrees
		return ok && errors.Is(pathErr.Err, fs.ErrPermission) && paths[pathErr.Path]
	})
}

// withoutServicePermissionErrors drops exactly the capture failures a
// successful service read resolves: permission denials on a service log path.
// Every other failure, including other errors about those paths, survives, so
// an incomplete archive is never reported as complete.
func withoutServicePermissionErrors(err error, paths map[string]bool) error {
	_, remaining := dropServicePermissionErrors(err, paths)
	return remaining
}

func dropServicePermissionErrors(err error, paths map[string]bool) (bool, error) {
	if err == nil {
		return false, nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		kept := make([]error, 0, len(joined.Unwrap()))
		changed := false
		for _, inner := range joined.Unwrap() {
			innerChanged, remaining := dropServicePermissionErrors(inner, paths)
			changed = changed || innerChanged
			if remaining != nil {
				kept = append(kept, remaining)
			}
		}
		if !changed {
			return false, err
		}
		switch len(kept) {
		case 0:
			return true, nil
		case 1:
			return true, kept[0]
		}
		return true, errors.Join(kept...)
	}
	// A wrapped error is unwrapped below; this acts on the leaf only, so the
	// assertion is deliberate rather than a missed wrapped error.
	if pathErr, ok := err.(*fs.PathError); ok { //nolint:errorlint // leaf check, wrappers handled above
		if paths[pathErr.Path] && errors.Is(pathErr.Err, fs.ErrPermission) {
			return true, nil
		}
		return false, err
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		changed, remaining := dropServicePermissionErrors(wrapped, paths)
		if !changed {
			return false, err
		}
		// A wrapper around a modified subtree is dropped so a failure the
		// service read did not resolve is never restored with it.
		return true, remaining
	}
	return false, err
}

func reportLogsFailure(err error, backend string) int {
	var remote *controljson.CallError
	permissionDenied := errors.As(err, &remote) && remote.Code == controljson.PermissionDeniedCode
	if runtime.GOOS == "linux" && !permissionDenied {
		if hint := permissionHint(err, backend); hint != "" {
			fmt.Fprintln(os.Stderr, hint)
		}
	}
	return reportFailure(err)
}

func diagnosticHeader() string {
	fields := buildinfo.Fields()
	metadata, _ := json.Marshal(fields)
	return fmt.Sprintf(
		"DobbyVPN diagnostics\nBuild: %s\nToolchain: %v\nPlatform: %v/%v\nConfiguration: %v\nCaptured: %s\n",
		metadata, fields["go_version"], fields["platform"], fields["architecture"], fields["configuration"],
		time.Now().UTC().Format(time.RFC3339Nano),
	)
}

// diagnosticInputs is one capture of the diagnostics destinations: the files
// this process may read locally plus the protected service log that the
// running service serves over its authenticated control socket.
type diagnosticInputs struct {
	snapshot *diagnostics.Snapshot
	remote   []controljson.StreamSegment
	tail     io.ReadCloser
}

// close releases the service read. The snapshot's lifecycle belongs to the
// caller because a follower keeps it open for the next poll.
func (inputs diagnosticInputs) close() error {
	if inputs.tail == nil {
		return nil
	}
	return inputs.tail.Close()
}

// exportInputs orders the export sections as the diagnostics format always
// has: the service log generations first, then the CLI log.
func (inputs diagnosticInputs) exportInputs() []diagnostics.ExportInput {
	ordered := make([]diagnostics.ExportInput, 0, len(inputs.remote)+len(inputs.snapshot.Inputs))
	for _, segment := range inputs.remote {
		size := segment.Size - segment.Offset
		tail := inputs.tail
		ordered = append(ordered, diagnostics.ExportInput{
			Path: segment.Path,
			Size: size,
			CopyTo: func(output io.Writer) (int64, error) {
				return io.CopyN(output, tail, size)
			},
		})
	}
	for _, input := range inputs.snapshot.Inputs {
		ordered = append(ordered, input.ExportInput())
	}
	return ordered
}

// captureDiagnosticInputs captures every diagnostics destination, routing a
// protected service log that this process may not read through the running
// service's control socket. since and metadataOnly pass through to the service
// read. A declined local read joins with the service failure so the existing
// permission hint still reports the underlying cause. Once the service read
// succeeds it is the only source of the service log's generations: any locally
// captured ones are closed and dropped, and only the permission denials it
// resolves are omitted from the returned error.
func captureDiagnosticInputs(ctx context.Context, client controljson.Client, paths []string, since map[string]int64, metadataOnly bool) (diagnosticInputs, error) {
	snapshot, captureErr := diagnostics.Capture(paths)
	inputs := diagnosticInputs{snapshot: snapshot}
	set, _ := serviceLogPaths(paths[0])
	if captureErr == nil || set == nil || !deniedPath(captureErr, set) {
		return inputs, captureErr
	}
	result, tail, callErr := client.CallStream(ctx, controljson.ReadServiceLogsMethod, struct {
		Since        map[string]int64 `json:"since"`
		MetadataOnly bool             `json:"metadata_only"`
	}{since, metadataOnly})
	if callErr != nil {
		return inputs, errors.Join(captureErr, callErr)
	}
	inputs.remote, inputs.tail = result.Segments, tail
	kept := snapshot.Inputs[:0]
	var closeErr error
	for _, input := range snapshot.Inputs {
		if set[input.Path] {
			closeErr = errors.Join(closeErr, input.File.Close())
			continue
		}
		kept = append(kept, input)
	}
	snapshot.Inputs = kept
	return inputs, errors.Join(withoutServicePermissionErrors(captureErr, set), closeErr)
}

func exportDiagnostics(ctx context.Context, client controljson.Client, destination string, paths []string) (resultErr error) {
	if err := applicationlog.Flush(); err != nil {
		return err
	}
	inputs, err := captureDiagnosticInputs(ctx, client, paths, nil, false)
	defer func() {
		if inputs.snapshot != nil {
			resultErr = errors.Join(resultErr, inputs.snapshot.Close())
		}
		resultErr = errors.Join(resultErr, inputs.close())
	}()
	if err != nil {
		return err
	}
	return diagnostics.ExportGzipContext(ctx, destination, inputs.exportInputs(), diagnosticHeader())
}

// Export remains available with a stopped service or a previous service version.
func flushServiceDiagnostics(client controljson.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := client.Call(ctx, "FlushDiagnostics", struct{}{}, nil)
	var unavailable *serviceUnavailableError
	var command *controljson.CallError
	if err == nil || errors.As(err, &unavailable) ||
		(errors.As(err, &command) && command.Code == string(sessionapi.FailureInvalidArgument) && command.Message == "unknown command") {
		return
	}
	applicationlog.Warn("DIAGNOSTICS", "Service diagnostics could not be flushed for export", map[string]any{logErrorField: err.Error()})
}

// Clear stores stable file identities and lengths; it never changes producer
// bytes. A later process and an existing follower both observe this boundary.
func saveViewBoundary(ctx context.Context, client controljson.Client, paths []string) (resultErr error) {
	inputs, err := captureDiagnosticInputs(ctx, client, paths, nil, true)
	defer func() {
		if inputs.snapshot != nil {
			resultErr = errors.Join(resultErr, inputs.snapshot.Close())
		}
		resultErr = errors.Join(resultErr, inputs.close())
	}()
	if err != nil {
		return err
	}
	offsets := make(map[string]int64, len(inputs.snapshot.Inputs)+len(inputs.remote))
	for _, input := range inputs.snapshot.Inputs {
		offsets[input.ID] = input.Size
	}
	for _, segment := range inputs.remote {
		offsets[segment.ID] = segment.Size
	}
	path, err := cliLogPath()
	if err != nil {
		return err
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o700); mkdirErr != nil {
		return mkdirErr
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".view-*")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, removeViewTemp(file.Name())) }()
	writeErr := json.NewEncoder(file).Encode(offsets)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(file.Name(), path+".view")
}

func removeViewTemp(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func readViewBoundary() (offsets map[string]int64, resultErr error) {
	path, err := cliLogPath()
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path + ".view")
	if errors.Is(err, os.ErrNotExist) {
		return map[string]int64{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	err = json.NewDecoder(io.LimitReader(file, 64*1024)).Decode(&offsets)
	return offsets, err
}

type logView struct {
	offsets  map[string]int64
	retained *diagnostics.Snapshot
}

func (view *logView) close() error {
	if view.retained == nil {
		return nil
	}
	return view.retained.Close()
}

func (view *logView) copyAvailable(ctx context.Context, client controljson.Client, output io.Writer, paths []string, boundary map[string]int64) error {
	since := make(map[string]int64, len(view.offsets)+len(boundary))
	for id, offset := range boundary {
		since[id] = offset
	}
	for id, offset := range view.offsets {
		since[id] = max(since[id], offset)
	}
	next, captureErr := captureDiagnosticInputs(ctx, client, paths, since, false)
	failures := []error{captureErr}
	if view.offsets == nil {
		view.offsets = map[string]int64{}
	}
	servicePaths, _ := serviceLogPaths(paths[0])
	live := make(map[string]int64, len(next.snapshot.Inputs)+len(next.remote)+len(view.offsets))
	// The diagnostics format keeps the service log's generations ahead of the
	// CLI log, including when only some of them are served remotely.
	if view.retained != nil {
		failures = append(failures, view.copyRetained(output, boundary, live, servicePaths, true)...)
	}
	if captureErr == nil {
		for _, segment := range next.remote {
			failures = append(failures, view.copyRemote(output, segment, next.tail))
			live[segment.ID] = view.offsets[segment.ID]
		}
	}
	if view.retained != nil {
		failures = append(failures, view.copyRetained(output, boundary, live, servicePaths, false)...)
		failures = append(failures, view.retained.Close())
	}
	for _, input := range next.snapshot.Inputs {
		failures = append(failures, view.copyInput(output, input, boundary))
		live[input.ID] = view.offsets[input.ID]
	}
	failures = append(failures, next.close())
	view.offsets, view.retained = live, next.snapshot
	return errors.Join(failures...)
}

// copyRetained drains the handles held from the previous poll, which stay
// readable after rotation renamed or removed their names. service selects the
// service log's generations so their sections stay ahead of the CLI log.
func (view *logView) copyRetained(output io.Writer, boundary, live map[string]int64, servicePaths map[string]bool, service bool) []error {
	var failures []error
	for _, input := range view.retained.Inputs {
		if servicePaths[input.Path] != service {
			continue
		}
		info, err := input.File.Stat()
		if err != nil {
			failures = append(failures, err)
			continue
		}
		input.Size = info.Size()
		failures = append(failures, view.copyInput(output, input, boundary))
		// The identity survives rotation, so its offset must too; otherwise the
		// next poll re-reads the renamed generation from its start.
		live[input.ID] = view.offsets[input.ID]
	}
	return failures
}

// copyRemote appends the service's own bytes for one generation. The offset
// only moves forward: bytes a retained local handle already drained after this
// read was requested are consumed from the shared tail without being printed.
func (view *logView) copyRemote(output io.Writer, segment controljson.StreamSegment, tail io.Reader) error {
	if segment.Offset < 0 || segment.Size < segment.Offset {
		return fmt.Errorf("invalid service log segment %s: size %d offset %d", segment.Path, segment.Size, segment.Offset)
	}
	previous := view.offsets[segment.ID]
	start := max(previous, segment.Offset)
	if start > segment.Size {
		start = segment.Size
	}
	skip := start - segment.Offset
	if skip > 0 {
		consumed, err := io.CopyN(io.Discard, tail, skip)
		view.offsets[segment.ID] = max(previous, segment.Offset+consumed)
		if err != nil {
			return err
		}
	}
	view.offsets[segment.ID] = max(view.offsets[segment.ID], start)
	remaining := segment.Size - start
	if remaining <= 0 {
		return nil
	}
	if _, err := fmt.Fprintf(output, "\n--- %s ---\n", segment.Path); err != nil {
		return err
	}
	count, err := io.CopyN(output, tail, remaining)
	view.offsets[segment.ID] = max(previous, start+count)
	return err
}

func (view *logView) copyInput(output io.Writer, input diagnostics.Input, boundary map[string]int64) error {
	offset := max(view.offsets[input.ID], boundary[input.ID])
	if offset >= input.Size {
		view.offsets[input.ID] = offset
		return nil
	}
	if _, err := fmt.Fprintf(output, "\n--- %s ---\n", input.Path); err != nil {
		return err
	}
	count, err := input.CopyTo(output, offset)
	view.offsets[input.ID] = offset + count
	return err
}

func streamDiagnostics(ctx context.Context, client controljson.Client, output io.Writer, paths []string, follow bool) (resultErr error) {
	if _, err := io.WriteString(output, diagnosticHeader()); err != nil {
		return err
	}
	view := &logView{}
	defer func() { resultErr = errors.Join(resultErr, view.close()) }()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		boundary, err := readViewBoundary()
		if err != nil {
			return fmt.Errorf("read log view boundary: %w", err)
		}
		if err := view.copyAvailable(ctx, client, output, paths, boundary); err != nil {
			return err
		}
		if !follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// uploadDiagnostics creates a fresh archive for each manual attempt and keeps
// upload credentials out of persistent preferences and diagnostic messages.
func uploadDiagnostics(ctx context.Context, client controljson.Client, paths []string) error {
	return uploadDiagnosticsWithHTTP(ctx, client, paths, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
}

func uploadDiagnosticsWithHTTP(ctx context.Context, client controljson.Client, paths []string, transport *http.Client) error {
	return uploadDiagnosticsWithLock(ctx, client, paths, transport, releaseUploadLock, (*os.File).Close)
}

func uploadDiagnosticsWithLock(ctx context.Context, client controljson.Client, paths []string, transport *http.Client, unlock, closeLock func(*os.File) error) error {
	receiptSaved := false
	err := withUploadLockOperations(false, unlock, closeLock, func(dir string) error {
		return uploadLocked(ctx, client, paths, transport, dir, func() { receiptSaved = true })
	})
	var staged *stagedUploadError
	if receiptSaved && errors.As(err, &staged) && staged.stage == uploadCleanup {
		return &confirmedUploadCleanupError{err}
	}
	return err
}

func uploadLocked(ctx context.Context, client controljson.Client, paths []string, transport *http.Client, tempDir string, onReceiptSaved func()) (resultErr error) {
	snapshot, snapshotErr := callSnapshot(ctx, client, "")
	if snapshotErr != nil {
		return snapshotErr
	}
	if err := cleanupUploadTemps(tempDir); err != nil {
		return atUploadStage(uploadCleanup, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Preparation follows archive creation so it can fence the exact bytes.
	// Flushing therefore happens before capture, and a failure aborts this
	// attempt instead of uploading an incomplete archive.
	if err := client.Call(ctx, "FlushDiagnostics", struct{}{}, nil); err != nil {
		return atUploadStage(uploadArchive, err)
	}
	if err := applicationlog.Flush(); err != nil {
		return atUploadStage(uploadArchive, err)
	}
	inputs, err := captureDiagnosticInputs(ctx, client, paths, nil, false)
	// The capture may hold readable handles and a service tail even when it
	// reports a residual failure, so its cleanup is installed before the error
	// check.
	defer func() {
		if inputs.snapshot != nil {
			resultErr = joinUploadCleanup(resultErr, inputs.snapshot.Close())
		}
		resultErr = joinUploadCleanup(resultErr, inputs.close())
	}()
	if err != nil {
		return atUploadStage(uploadArchive, err)
	}
	// The local identity only names the abandoned-upload temporary; the
	// backend chooses the distinct remote reference after fencing.
	local, localErr := uuid.NewV7()
	if localErr != nil {
		return atUploadStage(uploadArchive, localErr)
	}
	name := filepath.Join(tempDir, local.String()+".gz")
	if err := diagnostics.ExportGzipContext(ctx, name, inputs.exportInputs(), diagnosticHeader()); err != nil {
		return atUploadStage(uploadArchive, err)
	}
	defer func() { resultErr = joinUploadCleanup(resultErr, removeViewTemp(name)) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	info, statErr := os.Stat(name)
	if statErr != nil {
		return atUploadStage(uploadArchive, statErr)
	}
	var prepared sessionapi.LogUploadPreparation
	if err := client.Call(ctx, "PrepareLogUpload", struct {
		SessionID    string `json:"session_id"`
		Digest       string `json:"digest"`
		ArchiveBytes int64  `json:"archive_bytes"`
	}{snapshot.SessionID, snapshot.Digest, info.Size()}, &prepared); err != nil {
		return err
	}
	// The UUID comes from the fenced preparation, and is the remote filename.
	id, parseErr := uuid.Parse(prepared.Reference)
	if parseErr != nil || id.Version() != 7 || id.String() != prepared.Reference {
		return errors.New("invalid upload reference")
	}
	return sendLogArchive(ctx, transport, name, prepared, func() error {
		fmt.Println(prepared.Reference)
		if err := saveUploadPreference(prepared); err != nil {
			return atUploadStage(uploadReceipt, err)
		}
		onReceiptSaved()
		return nil
	})
}

func sendLogArchive(ctx context.Context, transport *http.Client, name string, prepared sessionapi.LogUploadPreparation, onCreated func() error) (resultErr error) {
	file, err := os.Open(name)
	if err != nil {
		return atUploadStage(uploadArchive, err)
	}
	defer func() { resultErr = joinUploadCleanup(resultErr, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return atUploadStage(uploadArchive, err)
	}
	if prepared.TimeoutSeconds <= 0 {
		return errors.New("log upload returned an invalid transfer duration")
	}
	transferCtx, cancel := context.WithTimeout(ctx, time.Duration(prepared.TimeoutSeconds)*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(transferCtx, http.MethodPut, prepared.Destination, io.NopCloser(file))
	if err != nil {
		return errors.New("invalid upload destination")
	}
	request.ContentLength = info.Size()
	request.Header.Set("Content-Type", "application/gzip")
	request.Header.Set("If-None-Match", "*")
	if prepared.Authorization != "" {
		request.Header.Set("Authorization", prepared.Authorization)
	}
	response, err := transport.Do(request)
	if err != nil {
		return atUploadStage(uploadTransfer, err)
	}
	defer func() { resultErr = joinUploadCleanup(resultErr, response.Body.Close()) }()
	if response.StatusCode != http.StatusCreated {
		return atUploadStage(uploadTransfer, uploadHTTPStatus(response.StatusCode))
	}
	return onCreated()
}

func saveUploadPreference(prepared sessionapi.LogUploadPreparation) (resultErr error) {
	path, pathErr := cliLogPath()
	if pathErr != nil {
		return pathErr
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, tempErr := os.CreateTemp(filepath.Dir(path), ".upload-preference-*")
	if tempErr != nil {
		return tempErr
	}
	defer func() { resultErr = joinUploadCleanupAt(uploadReceipt, resultErr, removeViewTemp(temp.Name())) }()
	metadata := struct {
		Reference string    `json:"reference"`
		Time      time.Time `json:"time"`
		Provider  string    `json:"provider"`
	}{prepared.Reference, time.Now().UTC(), prepared.Provider}
	writeErr := json.NewEncoder(temp).Encode(metadata)
	closeErr := temp.Close()
	if err := joinUploadCleanupAt(uploadReceipt, writeErr, closeErr); err != nil {
		return err
	}
	if err := replaceUploadPreference(temp.Name(), path+".upload"); err != nil {
		return err
	}
	return nil
}

// Cleanup is called only while the process holds the cross-process upload lock.
func cleanupUploadTemps(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".gz") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".gz")
		id, err := uuid.Parse(name)
		if err != nil || id.Version() != 7 || id.String() != name {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func cleanupAbandonedUploads() error {
	return withUploadLock(true, cleanupUploadTemps)
}

func withUploadLock(skipIfBusy bool, action func(string) error) error {
	return withUploadLockOperations(skipIfBusy, releaseUploadLock, (*os.File).Close, action)
}

func withUploadLockOperations(skipIfBusy bool, unlock, closeLock func(*os.File) error, action func(string) error) (resultErr error) {
	path, pathErr := cliLogPath()
	if pathErr != nil {
		return pathErr
	}
	dir := filepath.Join(filepath.Dir(path), "upload-temp")
	if mkdirErr := os.MkdirAll(dir, 0o700); mkdirErr != nil {
		return mkdirErr
	}
	lock, openErr := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if openErr != nil {
		return openErr
	}
	// The non-blocking startup pass only cleans abandoned files.
	stage := uploadPrepare
	if skipIfBusy {
		stage = uploadCleanup
	}
	defer func() { resultErr = joinUploadCleanupAt(stage, resultErr, closeLock(lock)) }()
	if err := tryUploadLock(lock); err != nil {
		if uploadLockContended(err) {
			if skipIfBusy {
				return nil
			}
			return errors.Join(errLogUploadBusy, err)
		}
		return fmt.Errorf("lock upload directory: %w", err)
	}
	defer func() { resultErr = joinUploadCleanupAt(stage, resultErr, unlock(lock)) }()
	return action(dir)
}
