package sessionapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestPublicFailuresKeepCausesPrivate(t *testing.T) {
	cause := &url.Error{Op: "Get", URL: "https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?token=TOKEN_CANARY", Err: errors.New("authorization=AUTH_CANARY")}
	failure := failureWithCause(FailureInvalidArgument, "configuration URL could not be fetched", cause)
	if got := PublicFailureMessage(failure); got != "configuration URL could not be fetched" {
		t.Fatalf("message = %q", got)
	}
	if !errors.Is(failure, cause) || CodeOf(failure) != FailureInvalidArgument {
		t.Fatal("lost internal classification or cause")
	}
	for _, err := range []error{cause, failure, errors.Join(failure, context.DeadlineExceeded), errors.Join(failure, context.Canceled)} {
		message := errorMessage(err)
		for _, secret := range []string{"CANARY", "subscription.invalid"} {
			if strings.Contains(message, secret) {
				t.Fatalf("retained error leaks %q", message)
			}
		}
	}
	if !strings.Contains(PublicFailureMessage(errors.Join(failure, context.DeadlineExceeded)), "timeout") {
		t.Fatal("lost timeout classification")
	}
	if !strings.Contains(PublicFailureMessage(errors.Join(failure, context.Canceled)), "canceled") {
		t.Fatal("lost cancellation classification")
	}
}

func TestRuntimeFailureSnapshotDoesNotRetainEndpoint(t *testing.T) {
	runtime := &switchRuntime{err: errors.New("dial tcp vpn.Example:443 password=RUNTIME_CANARY")}
	manager, _, id := newRetryManager(t, runtime)
	defer func() {
		snapshot, _ := manager.Snapshot(context.Background(), id)
		_, _ = manager.Stop(context.Background(), id, snapshot.Generation)
	}()
	startForRetry(t, manager, id, StartTarget{Mode: AutoSelect})
	snapshot := waitForSnapshot(t, manager, id, failedWithRetry)
	if snapshot.LastFailure == "" || snapshot.LastFailureMessage == "" {
		t.Fatal("lost failure metadata")
	}
	if strings.Contains(snapshot.LastFailureMessage, "RUNTIME_CANARY") || strings.Contains(snapshot.LastFailureMessage, "vpn.Example") {
		t.Fatalf("retained endpoint: %s", snapshot.LastFailureMessage)
	}
}

func TestStartupAndHealthFailuresKeepCausesPrivate(t *testing.T) {
	cause := errors.New("https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?token=TOKEN_CANARY")
	manager := NewManager(ManagerOptions{StartupFailure: cause})
	snapshot, err := manager.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.LastFailure == "" || strings.Contains(snapshot.LastFailureMessage, "CANARY") {
		t.Fatalf("unsafe startup failure: %+v", snapshot)
	}
	s := manager.session
	s.mu.Lock()
	manager.prepareHealthRecoveryLocked(s, s.generation, cause)
	message := s.lastFailureMessage
	s.mu.Unlock()
	if strings.Contains(message, "CANARY") || strings.Contains(message, "subscription.invalid") {
		t.Fatalf("unsafe health failure: %s", message)
	}
}

type redactionTransport func(*http.Request) (*http.Response, error)

func (f redactionTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestSubscriptionFetchKeepsTransportAndStatusButRedactsDiagnostics(t *testing.T) {
	readLog := captureLog(t)
	const source = "https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?token=TOKEN_CANARY"
	for _, status := range []int{0, http.StatusForbidden} {
		loader := DefaultConfigLoader{Client: &http.Client{Transport: redactionTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() != source {
				t.Fatalf("changed transport URL: %s", request.URL)
			}
			user, password, ok := request.BasicAuth()
			if !ok || user != "user" || password != "PASS_CANARY" {
				t.Fatal("transport credentials lost")
			}
			if status == 0 {
				return nil, errors.New("authorization=AUTH_CANARY")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("BODY_CANARY")), Header: make(http.Header)}, nil
		})}}
		_, err := loader.Load(context.Background(), []byte(source))
		if CodeOf(err) != FailureInvalidArgument {
			t.Fatalf("failure code = %s", CodeOf(err))
		}
		message := PublicFailureMessage(err)
		if strings.Contains(message, "CANARY") || strings.Contains(message, "subscription.invalid") {
			t.Fatalf("public fetch error leaked: %s", message)
		}
		if status != 0 && message != "configuration URL returned HTTP 403" {
			t.Fatalf("lost HTTP status: %s", message)
		}
	}
	if logged := readLog(); strings.Contains(logged, "CANARY") || strings.Contains(logged, "subscription.invalid") {
		t.Fatalf("fetch diagnostics leaked: %s", logged)
	}
}
