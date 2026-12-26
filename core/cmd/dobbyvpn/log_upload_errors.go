package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"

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
}

func (err *stagedUploadError) Error() string { return err.cause.Error() }
func (err *stagedUploadError) Unwrap() error { return err.cause }

func atUploadStage(stage logUploadStage, err error) error {
	if err == nil {
		return nil
	}
	return &stagedUploadError{stage: stage, cause: err}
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
	case errors.Is(err, fs.ErrPermission):
		failure.category, failure.message = "permission", "Permission denied."
	case errors.Is(err, errLogUploadBusy):
		failure.category, failure.message = "busy", "Another log upload is in progress."
	default:
		switch failure.stage {
		case uploadTransfer:
			failure.message = "Log upload did not finish. Try again, or export logs to share them."
		case uploadCleanup:
			failure.message = "Could not clean up temporary diagnostic files."
		case uploadReceipt:
			failure.message = "Logs were uploaded, but the latest upload number could not be saved."
		default:
			failure.message = "Could not prepare logs for upload. Export logs to share them."
		}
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

func reportLogUploadError(stage logUploadStage, err error) int {
	failure := describeUploadFailure(stage, err)
	if applicationlog.IsInitialized() {
		fields := map[string]any{"stage": string(failure.stage), "reason": failure.category}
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
	return failure.exit
}

func reportUploadCleanup(err error) {
	failure := describeUploadFailure(uploadCleanup, err)
	fmt.Fprintf(os.Stderr, "dobby-cli: upload temporary cleanup: %s\n", failure.message)
}
