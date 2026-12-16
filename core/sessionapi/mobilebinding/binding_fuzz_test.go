package mobilebinding

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"core/sessionapi"
	"core/sessionapi/wire"
)

// fakeManager records dispatch without touching a session, socket or service.
type fakeManager struct {
	calls []managerCall
}

type managerCall struct {
	method, sessionID                  string
	sequence, generation, activationID uint64
	source                             []byte
	target                             sessionapi.StartTarget
	reason, digest                     string
	archiveBytes                       int64
}

func (m *fakeManager) Configure(_ context.Context, sessionID string, sequence uint64, source []byte) (sessionapi.ConfigureResult, error) {
	m.calls = append(m.calls, managerCall{method: "Configure", sessionID: sessionID, sequence: sequence, source: append([]byte(nil), source...)})
	return sessionapi.ConfigureResult{}, nil
}

func (m *fakeManager) Start(_ context.Context, sessionID string, sequence uint64, target sessionapi.StartTarget) (sessionapi.StartResult, error) {
	m.calls = append(m.calls, managerCall{method: "Start", sessionID: sessionID, sequence: sequence, target: target})
	return sessionapi.StartResult{}, nil
}

func (m *fakeManager) Stop(_ context.Context, sessionID string, generation uint64) (sessionapi.StopResult, error) {
	m.calls = append(m.calls, managerCall{method: "Stop", sessionID: sessionID, generation: generation})
	return sessionapi.StopResult{}, nil
}

func (m *fakeManager) StopActivation(_ context.Context, sessionID string, generation, activationID uint64) (sessionapi.StopResult, error) {
	m.calls = append(m.calls, managerCall{method: "StopActivation", sessionID: sessionID, generation: generation, activationID: activationID})
	return sessionapi.StopResult{}, nil
}

func (m *fakeManager) StopActivationForCleanup(_ context.Context, sessionID string, generation, activationID uint64) (sessionapi.StopResult, error) {
	m.calls = append(m.calls, managerCall{method: "StopActivationForCleanup", sessionID: sessionID, generation: generation, activationID: activationID})
	return sessionapi.StopResult{}, nil
}

func (m *fakeManager) Snapshot(_ context.Context, sessionID string) (sessionapi.SnapshotResult, error) {
	m.calls = append(m.calls, managerCall{method: "Snapshot", sessionID: sessionID})
	return sessionapi.SnapshotResult{}, nil
}

func (m *fakeManager) PrepareLogUpload(_ context.Context, sessionID, digest string, archiveBytes int64) (sessionapi.LogUploadPreparation, error) {
	m.calls = append(m.calls, managerCall{method: "PrepareLogUpload", sessionID: sessionID, digest: digest, archiveBytes: archiveBytes})
	return sessionapi.LogUploadPreparation{}, nil
}

func (m *fakeManager) NetworkEvent(_ context.Context, sessionID, reason string) error {
	m.calls = append(m.calls, managerCall{method: "NetworkEvent", sessionID: sessionID, reason: reason})
	return nil
}

func decodeResponse(t *testing.T, response string) wire.Response[json.RawMessage] {
	t.Helper()
	var decoded wire.Response[json.RawMessage]
	if err := json.Unmarshal([]byte(response), &decoded); err != nil {
		t.Fatalf("response is not decodable: %v", err)
	}
	return decoded
}

// FuzzCallJSONParameters checks the shared desktop/iOS command-parameter
// decoder (CallJSONWithConfiguration) against untrusted method names and
// parameter bytes. Every response must be a decodable envelope carrying
// exactly one outcome; a panic anywhere fails the fuzz run.
func FuzzCallJSONParameters(f *testing.F) {
	for _, test := range parameterDispatchCases() {
		if test.hasConfiguration {
			continue
		}
		for _, suffix := range []string{"", " \t\r\n", "{}", " {}", " 0", " null", " true", ` "suffix"`, " [", " garbage"} {
			f.Add(test.method, []byte(test.params+suffix))
		}
	}
	for _, seed := range []struct {
		method string
		params string
	}{
		{"Snapshot", `{"session_id":"s"}`},
		{"Snapshot", ``},
		{"Snapshot", `null`},
		{"Snapshot", " \t\r\n"},
		{"Start", `{"mode":"` + string(sessionapi.AutoSelect) + `","index":-1,"expected_sequence":0}`},
		{"Start", `{"source":"[[Xray]]\noutbounds = []\n","index":0}`},
		{"Stop", `{"generation":0}`},
		{"Configure", `{"expected_sequence":-1}`},
		{"ParseImportLink", `{"link":"trojan://synthetic@host.invalid:443"}`},
		{"NetworkEvent", `{"reason":"network-change"}`},
		{"PrepareLogUpload", `{"session_id":"s","digest":"d","archive_bytes":1}`},
		{"Unknown", `{}`},
		{"", `{}`},
		{"Snapshot", `{"extra":1}`},
		{"Snapshot", `{"index":"x"}`},
		{"Snapshot", `not json`},
		{"Snapshot", `{"session_id":`},
	} {
		f.Add(seed.method, []byte(seed.params))
	}

	f.Fuzz(func(t *testing.T, method string, params []byte) {
		manager := &fakeManager{}
		binding := &Binding{manager: manager}
		response := binding.CallJSON(context.Background(), method, params)
		decoded := decodeResponse(t, response)
		if len(params) != 0 && !json.Valid(params) {
			if decoded.OK || decoded.Error == nil || decoded.Error.Code != string(sessionapi.FailureInvalidArgument) ||
				!strings.HasPrefix(decoded.Error.Message, "command parameters are invalid") {
				t.Fatalf("invalid JSON parameters accepted: %s", response)
			}
		}
		if decoded.OK {
			if decoded.Error != nil {
				t.Fatalf("successful response carries an error: %+v", decoded.Error)
			}
			assertSuccessfulDispatch(t, method, manager.calls)
			return
		}
		if decoded.Error == nil {
			t.Fatalf("failed response carries no error: %s", response)
		}
		if decoded.Error.Code == "" {
			t.Fatalf("failed response carries no error code: %s", response)
		}
		if len(manager.calls) != 0 {
			t.Fatalf("failed %s calls = %+v", method, manager.calls)
		}
	})
}

func assertSuccessfulDispatch(t *testing.T, method string, calls []managerCall) {
	t.Helper()
	switch method {
	case "Snapshot", "Start", "Configure", "Stop", "NetworkEvent", "PrepareLogUpload":
		if len(calls) != 1 {
			t.Fatalf("successful %s calls = %+v", method, calls)
		}
		dispatched := calls[0].method
		if dispatched != method && (method != "Stop" || dispatched != "StopActivation" && dispatched != "StopActivationForCleanup") {
			t.Fatalf("successful %s dispatched %s", method, dispatched)
		}
	default:
		if len(calls) != 0 {
			t.Fatalf("non-manager command %s calls = %+v", method, calls)
		}
	}
}

type parameterDispatchCase struct {
	name, method, params string
	rawConfiguration     []byte
	hasConfiguration     bool
	want                 managerCall
}

func parameterDispatchCases() []parameterDispatchCase {
	return []parameterDispatchCase{
		{
			name: "snapshot", method: "Snapshot", params: `{"session_id":"session-703"}`,
			want: managerCall{method: "Snapshot", sessionID: "session-703"},
		},
		{
			name: "guarded automatic cleanup", method: "Stop",
			params: `{"session_id":"session-703","generation":7,"activation_id":18446744073709551615,"acknowledge_failure":false}`,
			want:   managerCall{method: "StopActivationForCleanup", sessionID: "session-703", generation: 7, activationID: ^uint64(0)},
		},
		{
			name: "guarded preactivation cleanup", method: "Stop",
			params: `{"session_id":"session-703","generation":7,"acknowledge_failure":false}`,
			want:   managerCall{method: "StopActivationForCleanup", sessionID: "session-703", generation: 7},
		},
		{
			name: "guarded null preactivation cleanup", method: "Stop",
			params: `{"session_id":"session-703","generation":7,"activation_id":null,"acknowledge_failure":false}`,
			want:   managerCall{method: "StopActivationForCleanup", sessionID: "session-703", generation: 7},
		},
		{
			name: "selected start", method: "Start",
			params: `{"session_id":"session-703","expected_sequence":17,"mode":"PROFILE_INDEX","index":3,"replace_current":true,"digest":"inventory-703"}`,
			want: managerCall{method: "Start", sessionID: "session-703", sequence: 17,
				target: sessionapi.StartTarget{Mode: sessionapi.ProfileIndex, Index: 3, ReplaceCurrent: true, Digest: "inventory-703"}},
		},
		{
			name: "configure source", method: "Configure",
			params: `{"session_id":"session-703","expected_sequence":19,"source":"synthetic-config-703"}`,
			want:   managerCall{method: "Configure", sessionID: "session-703", sequence: 19, source: []byte("synthetic-config-703")},
		},
		{
			name: "configure mailbox", method: "Configure",
			params:           `{"session_id":"session-703","expected_sequence":19}`,
			rawConfiguration: []byte("mailbox-config-703"), hasConfiguration: true,
			want: managerCall{method: "Configure", sessionID: "session-703", sequence: 19, source: []byte("mailbox-config-703")},
		},
	}
}

// TestCallJSONParameterDecoding pins strict decoding and exact typed dispatch.
func TestCallJSONParameterDecoding(t *testing.T) {
	tests := []struct {
		name          string
		method        string
		params        string
		code          string
		messagePrefix string
		ok            bool
		wantCalls     []managerCall
	}{
		{name: "unknown parameter field", method: "Snapshot", params: `{"extra":1}`, code: string(sessionapi.FailureInvalidArgument), messagePrefix: "command parameters are invalid"},
		{name: "wrong parameter type", method: "Snapshot", params: `{"index":"x"}`, code: string(sessionapi.FailureInvalidArgument), messagePrefix: "command parameters are invalid"},
		{name: "non-JSON parameters", method: "Snapshot", params: `not json`, code: string(sessionapi.FailureInvalidArgument), messagePrefix: "command parameters are invalid"},
		{name: "truncated parameters", method: "Snapshot", params: `{"session_id":`, code: string(sessionapi.FailureInvalidArgument), messagePrefix: "command parameters are invalid"},
		{name: "whitespace only", method: "Snapshot", params: " \t\r\n", code: string(sessionapi.FailureInvalidArgument), messagePrefix: "command parameters are invalid"},
		{name: "zero stop generation", method: "Stop", params: `{"generation":0}`, code: string(sessionapi.FailureStaleGeneration), messagePrefix: "generation must be positive"},
		{name: "negative stop generation", method: "Stop", params: `{"generation":-1}`, code: string(sessionapi.FailureStaleGeneration), messagePrefix: "generation must be positive"},
		{name: "negative selected index", method: "Start", params: `{"index":-1}`, code: string(sessionapi.FailureInvalidArgument), messagePrefix: "profile index must be non-negative"},
		{name: "negative configure sequence", method: "Configure", params: `{"expected_sequence":-1}`, code: string(sessionapi.FailureInvalidArgument), messagePrefix: "configuration sequence must be non-negative"},
		{name: "unknown method", method: "Nope", params: `{}`, code: string(sessionapi.FailureInvalidArgument), messagePrefix: "unknown command"},
		{name: "snapshot dispatch", method: "Snapshot", params: `{}`, ok: true, wantCalls: []managerCall{{method: "Snapshot"}}},
		{name: "empty snapshot", method: "Snapshot", ok: true, wantCalls: []managerCall{{method: "Snapshot"}}},
		{name: "null snapshot", method: "Snapshot", params: `null`, ok: true, wantCalls: []managerCall{{method: "Snapshot"}}},
		{name: "auto mode accepts a negative index", method: "Start", params: `{"mode":"AUTO_SELECT","index":-1}`, ok: true,
			wantCalls: []managerCall{{method: "Start", target: sessionapi.StartTarget{Mode: sessionapi.AutoSelect, Index: -1}}}},
		{name: "configure without source", method: "Configure", params: `{"session_id":"session-703","expected_sequence":19}`, ok: true,
			wantCalls: []managerCall{{method: "Configure", sessionID: "session-703", sequence: 19}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := &fakeManager{}
			binding := &Binding{manager: manager}
			response := binding.CallJSON(context.Background(), test.method, []byte(test.params))
			assertParameterResponse(t, response, manager.calls, test.wantCalls, test.ok, test.code, test.messagePrefix)
		})
	}
	for _, test := range parameterDispatchCases() {
		for _, suffix := range []struct {
			name, value string
			ok          bool
		}{
			{"complete", "", true},
			{"trailing whitespace", " \t\r\n", true},
			{"adjacent object", "{}", false},
			{"second object", " {}", false},
			{"number", " 0", false},
			{"null", " null", false},
			{"boolean", " true", false},
			{"string", ` "suffix"`, false},
			{"truncated array", " [", false},
			{"garbage", " garbage", false},
		} {
			t.Run(test.name+"/"+suffix.name, func(t *testing.T) {
				manager := &fakeManager{}
				binding := &Binding{manager: manager}
				params := []byte(test.params + suffix.value)
				var response string
				if test.hasConfiguration {
					response = binding.CallJSONWithConfiguration(context.Background(), test.method, params, test.rawConfiguration, true)
				} else {
					response = binding.CallJSON(context.Background(), test.method, params)
				}
				var wantCalls []managerCall
				if suffix.ok {
					wantCalls = []managerCall{test.want}
				}
				assertParameterResponse(t, response, manager.calls, wantCalls, suffix.ok,
					string(sessionapi.FailureInvalidArgument), "command parameters are invalid")
			})
		}
	}
}

func assertParameterResponse(t *testing.T, response string, calls, wantCalls []managerCall, ok bool, code, messagePrefix string) {
	t.Helper()
	decoded := decodeResponse(t, response)
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
	if ok {
		if !decoded.OK || decoded.Error != nil {
			t.Fatalf("response = %s", response)
		}
		return
	}
	if decoded.OK || decoded.Error == nil {
		t.Fatalf("response = %s", response)
	}
	if decoded.Error.Code != code || !strings.HasPrefix(decoded.Error.Message, messagePrefix) {
		t.Fatalf("error = %s: %s, want %s: %s", decoded.Error.Code, decoded.Error.Message, code, messagePrefix)
	}
}
