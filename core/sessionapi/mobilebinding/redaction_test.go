package mobilebinding

import (
	"core/sessionapi"
	"core/sessionapi/wire"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestFailureResponseDoesNotAppendCause(t *testing.T) {
	cause := &url.Error{Op: "Get", URL: "https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?token=TOKEN_CANARY", Err: errors.New("authorization=AUTH_CANARY")}
	failure := &sessionapi.Error{Code: sessionapi.FailureInvalidArgument, Message: "configuration URL could not be fetched", Cause: cause}
	response := failed(failure)
	if strings.Contains(response, "CANARY") || strings.Contains(response, "subscription.invalid") {
		t.Fatalf("response contains private cause: %s", response)
	}
	var decoded wire.Response[any]
	if err := json.Unmarshal([]byte(response), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Error.Code != "INVALID_ARGUMENT" || decoded.Error.Message != failure.Message {
		t.Fatalf("lost failure metadata: %s", response)
	}
	if !errors.Is(failure, cause) {
		t.Fatal("lost original cause")
	}
}
