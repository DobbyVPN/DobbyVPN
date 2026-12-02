package sessionapi

import (
	"context"
	"core/log"
	"errors"
	"net"
)

// PublicFailureMessage keeps the Dobby-owned summary and classification while
// leaving the original cause chain available to internal retry/cleanup logic.
func PublicFailureMessage(err error) string {
	if err == nil {
		return ""
	}
	message := "operation failed"
	var domain *Error
	if errors.As(err, &domain) {
		message = log.RedactText(domain.Message)
	}
	if errors.Is(err, context.Canceled) {
		return message + " (canceled)"
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return message + " (timeout)"
	}
	return message
}
