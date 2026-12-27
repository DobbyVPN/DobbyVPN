package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"reflect"
	"runtime"
	"strings"
	"syscall"

	"core/clientserver/controljson"
	applicationlog "core/log"
	"core/sessionapi"
)

type logUploadStage string

const (
	uploadPrepare  logUploadStage = "prepare"
	uploadArchive  logUploadStage = "archive"
	uploadTransfer logUploadStage = "transfer"
	uploadCleanup  logUploadStage = "cleanup"
	uploadReceipt  logUploadStage = "receipt"
)

var errLogUploadBusy = errors.New("another log upload is in progress")

// Keep the internal cause available for classification. The upload command
// emits only the result of describeUploadFailure.
type stagedUploadError struct {
	stage logUploadStage
	cause error
	site  string
	line  int
}

func (err *stagedUploadError) Error() string { return err.cause.Error() }
func (err *stagedUploadError) Unwrap() error { return err.cause }

func atUploadStage(stage logUploadStage, err error) error {
	if err == nil {
		return nil
	}
	pc, _, line, _ := runtime.Caller(1)
	site := ""
	if fn := runtime.FuncForPC(pc); fn != nil {
		_, site, _ = strings.Cut(fn.Name(), ".")
		site, _, _ = strings.Cut(site, ".")
	}
	return &stagedUploadError{stage: stage, cause: err, site: site, line: line}
}

func joinUploadLockCleanup(primary, cleanup error) error {
	if cleanup == nil {
		return primary
	}
	// Unstaged failures normally default to prepare. Preserve that default
	// when lock cleanup also fails so the first failure still takes precedence.
	var staged *stagedUploadError
	if primary != nil && !errors.As(primary, &staged) {
		primary = atUploadStage(uploadPrepare, primary)
	}
	return errors.Join(primary, atUploadStage(uploadCleanup, cleanup))
}

type confirmedUploadCleanupError struct{ error }

func (err *confirmedUploadCleanupError) Unwrap() error { return err.error }

type uploadHTTPStatus int

func (status uploadHTTPStatus) Error() string {
	return fmt.Sprintf("log upload returned HTTP %d", status)
}

type uploadFailure struct {
	stage    logUploadStage
	category string
	code     string
	status   int
	message  string
	exit     int
}

func describeUploadFailure(stage logUploadStage, err error) uploadFailure {
	var staged *stagedUploadError
	if errors.As(err, &staged) {
		stage = staged.stage
	}
	failure := uploadFailure{stage: stage, category: "failed", exit: exitRuntime}
	var confirmedCleanup *confirmedUploadCleanupError
	if errors.As(err, &confirmedCleanup) {
		failure.message = "Logs were uploaded, but temporary diagnostic cleanup failed."
		return failure
	}
	var unavailable *serviceUnavailableError
	var remote *controljson.CallError
	var status uploadHTTPStatus
	var tlsError *tls.CertificateVerificationError
	var timeout net.Error
	var dns *net.DNSError
	cause := uploadPlatformCause(err)
	switch {
	case errors.As(err, &unavailable):
		failure.category, failure.exit = "service_unavailable", exitConnect
		reason, hint := unavailable.guidance()
		failure.message = reason + "; " + hint
	case errors.As(err, &remote):
		failure.describeRejection(remote)
	case errors.As(err, &status) && status >= 100 && status <= 599:
		failure.category, failure.status = "http_status", int(status)
		failure.message = fmt.Sprintf("Log upload was not confirmed (HTTP %d). Export logs to share them.", status)
	case errors.Is(err, context.Canceled):
		failure.category, failure.message = "canceled", "Log upload was canceled."
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		failure.category = "timeout"
		failure.message = "Log upload timed out. Try again, or export logs to share them."
	case errors.As(err, &tlsError):
		failure.category = "tls"
		failure.message = "Log upload could not verify the server certificate. Export logs to share them."
	case errors.Is(err, errLogUploadBusy):
		failure.category, failure.message = "busy", "Another log upload is in progress."
	case errors.As(err, &dns):
		failure.category, failure.message = "dns", "DNS lookup for the log upload server failed."
	case errors.Is(cause, syscall.ECONNREFUSED):
		failure.category, failure.message = "connection_refused", "The log upload server refused the connection."
	case errors.Is(cause, syscall.ECONNRESET):
		failure.category, failure.message = "connection_reset", "The log upload connection was reset."
	case errors.Is(cause, syscall.ENETUNREACH), errors.Is(cause, syscall.EHOSTUNREACH):
		failure.category, failure.message = "unreachable", "The log upload server is unreachable."
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		failure.category, failure.message = "unexpected_eof", "The log upload stream ended unexpectedly."
	case errors.Is(cause, syscall.ENOSPC):
		failure.category, failure.message = "disk_full", "Not enough disk space for log upload."
	case errors.Is(cause, syscall.EROFS):
		failure.category, failure.message = "read_only", "The file system is read-only."
	case errors.Is(cause, syscall.EIO):
		failure.category, failure.message = "io", "An I/O error occurred during log upload."
	case errors.Is(err, fs.ErrPermission):
		failure.category, failure.message = "permission", "Permission denied."
	default:
		switch failure.stage {
		case uploadTransfer:
			failure.message = "Log upload did not finish. Try again, or export logs to share them."
		case uploadCleanup:
			failure.message = "Could not clean up temporary diagnostic files."
		case uploadReceipt:
			failure.message = ""
		default:
			failure.message = "Could not prepare logs for upload. Export logs to share them."
		}
	}
	if failure.stage == uploadReceipt {
		failure.message = strings.TrimSpace("Logs were uploaded, but the latest upload number could not be saved. " + failure.message)
	}
	return failure
}

const windowsControlAccessHint = "Run dobby-cli as the user Dobby VPN was installed for, without another account."

// Codes and exact known archive refusals select fixed messages. Never echo
// the service's free-form text.
func (failure *uploadFailure) describeRejection(remote *controljson.CallError) {
	failure.category = "refused"
	code := remote.Code
	switch code {
	case string(sessionapi.FailureConflict):
		failure.exit, failure.code = exitConflict, code
		failure.message = "The configuration changed or log upload is unavailable. Export logs to share them."
	case string(sessionapi.FailureInvalidArgument):
		failure.exit, failure.code = exitArgs, code
		switch remote.Message {
		case "diagnostics archive exceeds upload size limit":
			failure.category = "archive_too_large"
			failure.message = "The diagnostic archive exceeds the upload size limit. Export logs to share them."
		case "diagnostics archive is empty":
			failure.category = "archive_empty"
			failure.message = "The diagnostic archive is empty."
		default:
			failure.message = "The upload request or archive was rejected. Export logs to share them."
		}
	case controljson.PermissionDeniedCode:
		failure.exit, failure.code = exitPermission, code
		failure.message = "The service denied permission to upload logs."
		if remote.Message == windowsControlAccessHint {
			failure.message = windowsControlAccessHint
		}
	case failurePendingApproval:
		failure.exit, failure.code = exitApproval, code
		failure.message = "The VPN service is waiting for system approval."
	case string(sessionapi.FailureNotConfigured):
		failure.code = code
		failure.message = "The VPN service has not loaded the configuration. Export logs to share them."
	default:
		failure.message = "The service could not prepare a log upload. Export logs to share them."
	}
}

// Record types and numeric codes, never error strings, paths or request data.
func uploadCauseChain(err error) string {
	var chain []string
	var visit func(error)
	visit = func(e error) {
		if e == nil || len(chain) >= 16 {
			return
		}
		typ := reflect.TypeOf(e)
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		name := typ.Name()
		if name == "" {
			name = "error"
		}
		if n, ok := e.(syscall.Errno); ok {
			name = fmt.Sprintf("errno=%d", n)
		}
		if staged, ok := e.(*stagedUploadError); ok {
			name = string(staged.stage)
		}
		chain = append(chain, name)
		if group, ok := e.(interface{ Unwrap() []error }); ok {
			for _, child := range group.Unwrap() {
				visit(child)
			}
		} else {
			visit(errors.Unwrap(e))
		}
	}
	visit(err)
	return strings.Join(chain, " -> ")
}

func reportLogUploadError(stage logUploadStage, err error) int {
	failure := describeUploadFailure(stage, err)
	if applicationlog.IsInitialized() {
		fields := map[string]any{"stage": string(failure.stage), "reason": failure.category}
		fields["cause_chain"] = uploadCauseChain(err)
		var staged *stagedUploadError
		if errors.As(err, &staged) && staged.site != "" {
			fields["upload_site"] = staged.site
			fields["upload_line"] = staged.line
		}
		if failure.code != "" {
			fields["failure_code"] = failure.code
		}
		if failure.status != 0 {
			fields["http_status"] = failure.status
		}
		applicationlog.Error("CLI", failure.message, fields)
	}
	if failure.code != "" {
		fmt.Fprintf(os.Stderr, "dobby-cli: log upload %s: %s (%s)\n", failure.stage, failure.message, failure.code)
	} else {
		fmt.Fprintf(os.Stderr, "dobby-cli: log upload %s: %s\n", failure.stage, failure.message)
	}
	if !applicationlog.IsInitialized() {
		fmt.Fprintf(os.Stderr, "dobby-cli: reason=%s cause_chain=%s", failure.category, uploadCauseChain(err))
		var staged *stagedUploadError
		if errors.As(err, &staged) && staged.site != "" {
			fmt.Fprintf(os.Stderr, " upload_site=%s:%d", staged.site, staged.line)
		}
		fmt.Fprintln(os.Stderr)
	}
	return failure.exit
}

func reportUploadCleanup(err error) {
	failure := describeUploadFailure(uploadCleanup, err)
	fmt.Fprintf(os.Stderr, "dobby-cli: upload temporary cleanup: %s\n", failure.message)
}
