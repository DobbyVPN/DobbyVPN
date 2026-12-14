package controljson

import (
	"bufio"
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// FuzzReadLineBounded checks the bounded one-line framing used by desktop
// control requests: it returns the first newline-terminated line without the
// newline (or the whole input at EOF) and rejects any first line longer than
// maxRequestBytes.
func FuzzReadLineBounded(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		[]byte("\n"),
		[]byte("x"),
		[]byte("x\ny\n"),
		append(bytes.Repeat([]byte("a"), 4095), '\n'),
		append(bytes.Repeat([]byte("a"), 4096), '\n'),
		append(bytes.Repeat([]byte("a"), maxRequestBytes-1), '\n'),
		append(bytes.Repeat([]byte("a"), maxRequestBytes), '\n'),
		bytes.Repeat([]byte("a"), maxRequestBytes+1),
		bytes.Repeat([]byte("a"), maxRequestBytes),
		[]byte("a\x00b\nc"),
		[]byte("\n\n\n"),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		reader := bufio.NewReaderSize(bytes.NewReader(data), 4096)
		line, err := readLineBounded(reader, maxRequestBytes)
		index := bytes.IndexByte(data, '\n')
		firstLineLen := len(data)
		if index >= 0 {
			firstLineLen = index + 1
		}
		switch {
		case firstLineLen > maxRequestBytes:
			if err == nil {
				t.Fatalf("line of %d bytes was accepted (limit %d)", firstLineLen, maxRequestBytes)
			}
			if line != nil {
				t.Fatalf("rejected line returned data")
			}
		case len(data) == 0:
			if err == nil {
				t.Fatalf("empty input returned a line")
			}
			if line != nil {
				t.Fatalf("empty input returned data")
			}
		default:
			if err != nil {
				t.Fatalf("line of %d bytes was rejected: %v", firstLineLen, err)
			}
			if len(line) > maxRequestBytes {
				t.Fatalf("line of %d bytes exceeds the limit", len(line))
			}
			want := data
			if index >= 0 {
				want = data[:index]
			}
			if !bytes.Equal(line, want) {
				t.Fatalf("line = %q, want %q", line, want)
			}
		}
	})
}

// FuzzRequestEnvelope checks the one-request JSON envelope and the bounded
// identity fields copied into diagnostics: decoding never panics, and every
// derived request identity and diagnostic field set stays within its
// documented bounds. The complementary literal tables below check exact
// preservation, which bounds alone cannot establish.
func FuzzRequestEnvelope(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{}`),
		[]byte(`{"method":"Snapshot","params":{"session_id":"s"}}`),
		[]byte(`{"method":"Snapshot","params":null}`),
		[]byte(`{"method":"","params":{}}`),
		[]byte(`{"method":"Start","params":{"generation":5},"request_id":"abc-123","diagnostic_sampled":true}`),
		[]byte(`{"request_id":"` + strings.Repeat("a", 65) + `"}`),
		[]byte(`{"request_id":"backend-` + strings.Repeat("a", 57) + `"}`),
		[]byte(`{"request_id":"has spaces"}`),
		[]byte(`{"method":5,"params":[]}`),
		[]byte(`{"method":"X","params":{"session_id":123,"generation":"5"}}`),
		[]byte(`{`),
		[]byte(`[]`),
		[]byte(`{"params":{}}`),
		[]byte(`{"request_id":"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-","params":{"session_id":"` + strings.Repeat("s", 128) + `","generation":17,"expected_sequence":29}}`),
		[]byte(`{"params":{"generation":0,"expected_sequence":0}}`),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var request Request
		if err := json.Unmarshal(data, &request); err != nil {
			return
		}
		id := requestIdentity(request.RequestID)
		checkRequestIdentity(t, id)
		checkRequestFields(t, requestFields(id, request.Method, request.Params), id, request.Method)
	})
}

// TestRequestIdentityPreservation uses literal expectations independent of the
// production validator; generated fallback bytes are deliberately unspecified.
func TestRequestIdentityPreservation(t *testing.T) {
	for _, tc := range []struct {
		name, envelope, wantID string
		decodeError            bool
	}{
		{"simple", `{"request_id":"abc-123"}`, "abc-123", false},
		{"mixed", `{"request_id":"Az09_Za"}`, "Az09_Za", false},
		{"backend caller", `{"request_id":"backend-caller_7"}`, "backend-caller_7", false},
		{"64 bytes", `{"request_id":"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"}`, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-", false},
		{"absent", `{}`, "", false},
		{"empty", `{"request_id":""}`, "", false},
		{"null", `{"request_id":null}`, "", false},
		{"65 bytes", `{"request_id":"` + strings.Repeat("a", 65) + `"}`, "", false},
		{"oversized backend", `{"request_id":"backend-` + strings.Repeat("a", 57) + `"}`, "", false},
		{"spaces", `{"request_id":"has spaces"}`, "", false},
		{"punctuation", `{"request_id":"abc!"}`, "", false},
		{"non ASCII", `{"request_id":"café"}`, "", false},
		{"number", `{"request_id":7}`, "", true},
		{"boolean", `{"request_id":true}`, "", true},
		{"array", `{"request_id":[]}`, "", true},
		{"object", `{"request_id":{}}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request Request
			err := json.Unmarshal([]byte(tc.envelope), &request)
			if (err != nil) != tc.decodeError {
				t.Fatalf("decode error = %v, want error %v", err, tc.decodeError)
			}
			if err != nil {
				return
			}
			got := requestIdentity(request.RequestID)
			checkRequestIdentity(t, got)
			if tc.wantID != "" {
				if got != tc.wantID {
					t.Fatalf("identity = %q, want %q", got, tc.wantID)
				}
			} else if !strings.HasPrefix(got, "backend-") {
				t.Fatalf("fallback identity = %q, want backend- prefix", got)
			}
		})
	}
}

// TestRequestFieldsExtraction compares complete diagnostic maps, including
// omission semantics and exact int64 values, without a JSON numeric round trip.
func TestRequestFieldsExtraction(t *testing.T) {
	for _, tc := range []struct {
		name, params string
		want         map[string]any
	}{
		{"session", `{"session_id":"session_7"}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "session_id": "session_7"}},
		{"generation", `{"generation":17}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(17)}},
		{"sequence", `{"expected_sequence":29}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "expected_sequence": int64(29)}},
		{"all three", `{"session_id":"session_7","generation":17,"expected_sequence":29,"unknown":"discard"}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "session_id": "session_7", "generation": int64(17), "expected_sequence": int64(29)}},
		{"zeros", `{"generation":0,"expected_sequence":0}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(0), "expected_sequence": int64(0)}},
		{"negatives", `{"generation":-17,"expected_sequence":-29}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(-17), "expected_sequence": int64(-29)}},
		{"limits", `{"generation":-9223372036854775808,"expected_sequence":9223372036854775807}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(-9223372036854775808), "expected_sequence": int64(9223372036854775807)}},
		{"above float precision", `{"generation":9007199254740993,"expected_sequence":9007199254740995}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(9007199254740993), "expected_sequence": int64(9007199254740995)}},
		{"128 bytes", `{"session_id":"` + strings.Repeat("s", 128) + `"}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "session_id": strings.Repeat("s", 128)}},
		{"129 bytes", `{"session_id":"` + strings.Repeat("s", 129) + `","generation":17,"expected_sequence":29}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(17), "expected_sequence": int64(29)}},
		{"multibyte 128", `{"session_id":"` + strings.Repeat("é", 64) + `"}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "session_id": strings.Repeat("é", 64)}},
		{"multibyte 129", `{"session_id":"` + strings.Repeat("é", 64) + `x","generation":17}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(17)}},
		{"empty session", `{"session_id":"","generation":17,"expected_sequence":29}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "generation": int64(17), "expected_sequence": int64(29)}},
		{"null numbers", `{"session_id":"s","generation":null,"expected_sequence":null}`, map[string]any{"request_id": "caller_7", "method": "Snapshot", "session_id": "s"}},
		{"wrong session", `{"session_id":7,"generation":17,"expected_sequence":29}`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"wrong generation", `{"session_id":"s","generation":"17","expected_sequence":29}`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"wrong sequence", `{"session_id":"s","generation":17,"expected_sequence":true}`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"generation overflow", `{"session_id":"s","generation":9223372036854775808,"expected_sequence":29}`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"sequence underflow", `{"session_id":"s","generation":17,"expected_sequence":-9223372036854775809}`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"nil", "", map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"empty params", "", map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"empty object", `{}`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"null", `null`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"malformed", `{`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"array", `[]`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"string", `"text"`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"number", `7`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
		{"boolean", `true`, map[string]any{"request_id": "caller_7", "method": "Snapshot"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var params json.RawMessage
			if tc.name != "nil" {
				params = json.RawMessage(tc.params)
			}
			got := requestFields("caller_7", "Snapshot", params)
			checkRequestFields(t, got, "caller_7", "Snapshot")
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("fields = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// checkRequestIdentity verifies the bounded identity copied into diagnostics:
// a client-supplied id is kept only when it is short and safe, otherwise a
// generated backend identity replaces it.
func checkRequestIdentity(t *testing.T, id string) {
	t.Helper()
	if id == "" {
		t.Fatalf("request identity is empty")
	}
	if len(id) > 64 {
		t.Fatalf("request identity %q is longer than 64 bytes", id)
	}
	for _, character := range id {
		if (character < '0' || character > '9') && (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') && character != '-' && character != '_' {
			t.Fatalf("request identity %q carries an unsafe character", id)
		}
	}
}

// checkRequestFields verifies the diagnostic field set and the bounds of the
// identity values copied out of untrusted parameters.
func checkRequestFields(t *testing.T, fields map[string]any, id, method string) {
	t.Helper()
	if got := fields["request_id"]; got != id {
		t.Fatalf("request_id = %v, want %q", got, id)
	}
	if got := fields["method"]; got != method {
		t.Fatalf("method = %v, want %q", got, method)
	}
	for key := range fields {
		switch key {
		case "request_id", "method", "session_id", "generation", "expected_sequence":
		default:
			t.Fatalf("unexpected diagnostic field %q", key)
		}
	}
	if value, present := fields["session_id"]; present {
		text, ok := value.(string)
		if !ok || len(text) == 0 || len(text) > 128 {
			t.Fatalf("session_id diagnostic = %v", value)
		}
	}
	for _, key := range []string{"generation", "expected_sequence"} {
		if value, present := fields[key]; present {
			if _, ok := value.(int64); !ok {
				t.Fatalf("%s diagnostic = %v (%T)", key, value, value)
			}
		}
	}
}
