package mobilebinding

import (
	"context"

	"core/sessionapi"
	"core/sessionapi/wire"
)

type subscriptionAttemptOwner interface {
	ReserveSubscriptionAttempt(sessionID, id string) error
	RunSubscriptionAttempt(sessionID, id string, run func() (sessionapi.ConfigureResult, error)) (sessionapi.ConfigureResult, error)
	SubscriptionAttemptStatus(sessionID, id string) sessionapi.SubscriptionAttempt
}

type subscriptionAttemptKey struct{}

func withSubscriptionAttempt(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, subscriptionAttemptKey{}, id)
}

func (b *Binding) runSubscriptionAttempt(ctx context.Context, sessionID string,
	run func() (sessionapi.ConfigureResult, error),
) (sessionapi.ConfigureResult, error) {
	id, ok := ctx.Value(subscriptionAttemptKey{}).(string)
	if !ok {
		return run()
	}
	owner, supported := b.manager.(subscriptionAttemptOwner)
	if !supported {
		return sessionapi.ConfigureResult{}, &sessionapi.Error{
			Code: sessionapi.FailureUnsupported, Message: "subscription attempt status is unavailable",
		}
	}
	return owner.RunSubscriptionAttempt(sessionID, id, run)
}

func (b *Binding) subscriptionAttemptCommand(method string, params configurationCommandParams) (string, bool) {
	switch method {
	case "ReserveSubscriptionAttempt", "SubscriptionAttemptStatus":
		return b.subscriptionAttemptControl(method, params), true
	case "RefreshSubscription":
	case "Configure":
		if params.ManualRefresh {
			break
		}
		fallthrough
	default:
		if params.SubscriptionAttemptID != "" {
			return failed(&sessionapi.Error{
				Code: sessionapi.FailureInvalidArgument, Message: "subscription attempt ID requires a manual refresh",
			}), true
		}
	}
	return "", false
}

func (b *Binding) subscriptionAttemptControl(method string, params configurationCommandParams) string {
	owner, ok := b.manager.(subscriptionAttemptOwner)
	if !ok {
		return failed(&sessionapi.Error{Code: sessionapi.FailureUnsupported, Message: "subscription attempt status is unavailable"})
	}
	if method == "ReserveSubscriptionAttempt" {
		if err := owner.ReserveSubscriptionAttempt(params.SessionID, params.SubscriptionAttemptID); err != nil {
			return failed(err)
		}
		return success(struct{}{})
	}
	result := owner.SubscriptionAttemptStatus(params.SessionID, params.SubscriptionAttemptID)
	response := struct {
		State    string        `json:"state"`
		Digest   string        `json:"digest,omitempty"`
		Sequence uint64        `json:"sequence,omitempty"`
		Failure  *wire.Failure `json:"failure,omitempty"`
	}{State: result.State, Digest: result.Digest, Sequence: result.Sequence}
	if result.Err != nil {
		response.Failure = failureDTO(result.Err)
	}
	return success(response)
}
