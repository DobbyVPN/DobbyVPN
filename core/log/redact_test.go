package log

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The text table is mirrored by DiagnosticRedactionTest.kt; change both sides
// together so the Go and Kotlin record writers keep the same rules.
func TestRedactText(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "subscription url with query",
			input: "Loading subscription revision=104 source=https://example.test/sub?token=SYNTHETIC_SECRET&id=7",
			want:  "Loading subscription revision=104 source=[redacted]",
		},
		{
			name:  "compressed ipv6 trailing",
			input: "peer=2001:db8::",
			want:  "peer=[redacted]",
		},
		{
			name:  "compressed ipv6 two groups",
			input: "peer=fe80::1.",
			want:  "peer=[redacted].",
		},
		{
			name:  "compressed ipv6 leading",
			input: "peer=3fff::1",
			want:  "peer=[redacted]",
		},
		{
			name:  "bracketed ipv6 keeps port",
			input: "peer=[fe80::1]:443",
			want:  "peer=[redacted]:443",
		},
		{
			name:  "loopback ipv6",
			input: "loopback ::1",
			want:  "loopback [redacted]",
		},
		{
			name:  "zoned ipv6",
			input: "link-local fe80::1%eth0",
			want:  "link-local [redacted]",
		},
		{
			name:  "bracketed zoned ipv6",
			input: "[fe80::1%eth0]:443",
			want:  "[redacted]:443",
		},
		{
			name:  "ipv4 keeps port",
			input: "tcp:10.20.30.40:443",
			want:  "tcp:[redacted]:443",
		},
		{
			name:  "hostname keeps port",
			input: "server=tunnel.example.net:443",
			want:  "server=[redacted]:443",
		},
		{
			name:  "idn suffix keeps port",
			input: "server=tunnel.example.xn--p1ai:443",
			want:  "server=[redacted]:443",
		},
		{
			name:  "uppercase idn suffix keeps port",
			input: "server=tunnel.example.XN--P1AI:443",
			want:  "server=[redacted]:443",
		},
		{
			name:  "mac address",
			input: "mac=aa:bb:cc:dd:ee:ff",
			want:  "mac=[redacted]",
		},
		{
			name:  "qualified go type stays readable",
			input: "net.OpError: dial tcp: connection refused",
			want:  "net.OpError: dial tcp: connection refused",
		},
		{
			name:  "qualified java type stays readable",
			input: "java.net.UnknownHostException",
			want:  "java.net.UnknownHostException",
		},
		{
			name:  "acronym-prefixed io type stays readable",
			input: "java.io.IOException",
			want:  "java.io.IOException",
		},
		{
			name:  "acronym-prefixed ssl type stays readable",
			input: "javax.net.ssl.SSLHandshakeException",
			want:  "javax.net.ssl.SSLHandshakeException",
		},
		{
			name:  "time is not an address",
			input: "12:30:45",
			want:  "12:30:45",
		},
		{
			name:  "ratio is not an address",
			input: "ratio 1:2:3",
			want:  "ratio 1:2:3",
		},
		{
			name:  "version is not a hostname",
			input: "version 1.26.10",
			want:  "version 1.26.10",
		},
		{
			name:  "duration is not a hostname",
			input: "duration=1.5s",
			want:  "duration=1.5s",
		},
		{
			name:  "file name still redacts",
			input: "config.json",
			want:  "[redacted]",
		},
		{
			name:  "operational fields stay",
			input: "phase=connect generation=2 session=abc123",
			want:  "phase=connect generation=2 session=abc123",
		},
		{
			name:  "ipv4 mapped ipv6",
			input: "mapped ::ffff:192.168.0.1",
			want:  "mapped [redacted]",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := redactText(test.input); got != test.want {
				t.Errorf("redactText(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestRedactValueEncodedJSON(t *testing.T) {
	const link = "https://example.test/sub?token=SYNTHETIC_SECRET&id=7"

	t.Run("map value", func(t *testing.T) {
		decoded := rawObject(t, redactValue(map[string]any{"source": link, "port": 8443}))
		if decoded["source"] != redacted {
			t.Errorf("source = %v, want %q", decoded["source"], redacted)
		}
		if decoded["port"] != float64(8443) {
			t.Errorf("port = %v, want 8443", decoded["port"])
		}
	})

	t.Run("struct value", func(t *testing.T) {
		type policy struct {
			Source string `json:"source"`
			Port   int    `json:"port"`
		}
		decoded := rawObject(t, redactValue(policy{Source: link, Port: 8443}))
		if decoded["source"] != redacted {
			t.Errorf("source = %v, want %q", decoded["source"], redacted)
		}
		if decoded["port"] != float64(8443) {
			t.Errorf("port = %v, want 8443", decoded["port"])
		}
	})

	t.Run("nested map value", func(t *testing.T) {
		decoded := rawObject(t, redactValue(map[string]any{"detail": map[string]string{"link": link}}))
		nested, ok := decoded["detail"].(map[string]any)
		if !ok {
			t.Fatalf("detail = %v, want an object", decoded["detail"])
		}
		if nested["link"] != redacted {
			t.Errorf("link = %v, want %q", nested["link"], redacted)
		}
	})

	t.Run("pre-escaped raw message", func(t *testing.T) {
		raw := json.RawMessage(`{"source":"https://example.test/sub?id=1\u0026token=SYNTHETIC_SECRET"}`)
		value, ok := redactValue(raw).(json.RawMessage)
		if !ok {
			t.Fatalf("redactValue returned %T, want json.RawMessage", redactValue(raw))
		}
		if strings.Contains(string(value), "SYNTHETIC_SECRET") || strings.Contains(string(value), `\u0026`) {
			t.Errorf("raw message kept the encoded query: %s", value)
		}
		decoded := rawObject(t, value)
		if decoded["source"] != redacted {
			t.Errorf("source = %v, want %q", decoded["source"], redacted)
		}
	})

	t.Run("nil url guard", func(t *testing.T) {
		var typed *url.URL
		if got := redactValue(typed); got != nil {
			t.Errorf("redactValue(nil URL) = %#v, want nil", got)
		}
	})

	t.Run("url keeps no query", func(t *testing.T) {
		parsed, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		if got := redactValue(*parsed); got != redacted {
			t.Errorf("redactValue(URL) = %v, want %q", got, redacted)
		}
	})

	t.Run("unsupported value falls back to text", func(t *testing.T) {
		got, ok := redactValue(make(chan int)).(string)
		if !ok {
			t.Fatalf("redactValue returned %T, want a string fallback", redactValue(make(chan int)))
		}
		if got == "" {
			t.Error("fallback text is empty")
		}
	})
}

func TestLoggerRetainsNoQuerySecrets(t *testing.T) {
	isolateLogger(t)
	const link = "https://example.test/sub?token=SYNTHETIC_SECRET&id=7"
	path := filepath.Join(t.TempDir(), "diagnostics.log")
	if err := SetPath(path); err != nil {
		t.Fatalf("SetPath: %v", err)
	}
	Info("subscription", "Loading subscription source="+link, map[string]any{
		"source": link,
		"detail": map[string]string{"link": link},
		"port":   8443,
	})
	if err := SetPolicy("digest-value", map[string]any{"source": link, "port": 8443}); err != nil {
		t.Fatalf("SetPolicy: %v", err)
	}
	if err := SetPolicyDetail("bypass", []string{link}); err != nil {
		t.Fatalf("SetPolicyDetail: %v", err)
	}
	Info("session", "phase=connect server=tunnel.example.net", map[string]any{"phase": "connect"})
	if err := Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	text := string(content)
	if strings.Contains(text, "SYNTHETIC_SECRET") {
		t.Errorf("retained records contain the query secret:\n%s", text)
	}
	if strings.Contains(text, `\u0026`) {
		t.Errorf("retained records contain an escaped query separator:\n%s", text)
	}
	if !strings.Contains(text, redacted) {
		t.Errorf("retained records carry no redaction marker:\n%s", text)
	}
	if !strings.Contains(text, "phase=connect") || !strings.Contains(text, "8443") {
		t.Errorf("non-sensitive fields were lost:\n%s", text)
	}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if !json.Valid([]byte(line)) {
			t.Errorf("retained record is not JSON: %s", line)
		}
	}

	initMu.Lock()
	retained := string(policyContext["policy"])
	detail := string(policyContext["bypass"])
	initMu.Unlock()
	if strings.Contains(retained, "SYNTHETIC_SECRET") || !strings.Contains(retained, redacted) {
		t.Errorf("retained policy = %s", retained)
	}
	if strings.Contains(detail, "SYNTHETIC_SECRET") || !strings.Contains(detail, redacted) {
		t.Errorf("retained policy detail = %s", detail)
	}
}

func rawObject(t *testing.T, value any) map[string]any {
	t.Helper()
	raw, ok := value.(json.RawMessage)
	if !ok {
		t.Fatalf("redactValue returned %T, want json.RawMessage", value)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("redacted value is not JSON: %v (%s)", err, raw)
	}
	return decoded
}

// isolateLogger clears the process-wide logger and policy state for one test
// and restores them afterwards.
func isolateLogger(t *testing.T) {
	t.Helper()
	initMu.Lock()
	savedPending := lg.pending
	savedPolicy := policyContext
	lg.pending = nil
	policyContext = nil
	initMu.Unlock()
	t.Cleanup(func() {
		_ = Close()
		initMu.Lock()
		lg.pending = savedPending
		policyContext = savedPolicy
		initMu.Unlock()
	})
}

func TestCredentialFieldsAndEscapedURLs(t *testing.T) {
	for _, source := range []string{
		`https://subscription.invalid/sub?x="&token=TRAILING_CANARY`,
		`https://subscription.invalid/sub?x=\&token=TRAILING_CANARY`,
	} {
		raw, _ := json.Marshal(map[string]any{"detail": map[string]any{"Source_URL": source, "Password": "PASSWORD_CANARY", "Authorization": "Bearer AUTH_CANARY", "private-key": "KEY_CANARY", "token": "00000000-1111-2222-3333-444444444444", "host": "edge", "port": 443}})
		for _, value := range []any{
			source,
			map[string]any{"detail": map[string]any{"source": source, "PASSWORD": "PASSWORD_CANARY", "authorization": "Basic AUTH_CANARY", "host": "vpn.Example", "port": 443}},
			struct {
				Source   string
				Password string
				Port     int
			}{source, "PASSWORD_CANARY", 443},
			json.RawMessage(raw),
		} {
			redactedValue := redactValue(value)
			encoded, err := json.Marshal(redactedValue)
			if err != nil {
				t.Fatal(err)
			}
			for _, canary := range []string{"TRAILING_CANARY", "PASSWORD_CANARY", "AUTH_CANARY", "KEY_CANARY", "00000000-1111-2222-3333-444444444444", "vpn.Example", "subscription.invalid"} {
				if strings.Contains(string(encoded), canary) {
					t.Fatalf("%T leaks %s: %s", value, canary, encoded)
				}
			}
			if !json.Valid(encoded) {
				t.Fatalf("invalid JSON: %s", encoded)
			}
		}
	}
	for _, input := range []string{"peer=edge:443", "peer=vpn.Example:443", "peer=vpn.рф:443"} {
		if got := redactText(input); got != "peer=[redacted]:443" {
			t.Fatalf("endpoint = %q", got)
		}
	}
	for _, input := range []string{`password=PASSWORD_CANARY`, `Authorization: Bearer AUTH_CANARY`, `private_key="KEY_CANARY"`} {
		if got := redactText(input); strings.Contains(got, "CANARY") {
			t.Fatalf("credential = %q", got)
		}
	}
}

func TestCredentialsRedactBeforeAndAfterLoggerInitialization(t *testing.T) {
	isolateLogger(t)
	_ = Close()
	fields := map[string]any{"TOKEN": "STARTUP_CANARY", "nested": map[string]any{"password": "PASSWORD_CANARY", "host": "edge", "port": 443}}
	Info("test", "startup", fields)
	path := filepath.Join(t.TempDir(), "diagnostic.jsonl")
	if err := SetPath(path); err != nil {
		t.Fatal(err)
	}
	Info("test", "initialized", fields)
	if err := Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "CANARY") || strings.Contains(string(data), `"edge"`) {
		t.Fatalf("credential retained: %s", data)
	}
	if !strings.Contains(string(data), "startup") || !strings.Contains(string(data), "initialized") || !strings.Contains(string(data), "443") {
		t.Fatalf("missing safe records: %s", data)
	}
	if fields["TOKEN"] != "STARTUP_CANARY" {
		t.Fatal("mutated caller fields")
	}
}

func TestFatalPanicContainsNoOriginalMessage(t *testing.T) {
	isolateLogger(t)
	defer func() {
		recovered := recover()
		message, ok := recovered.(string)
		if !ok || strings.Contains(message, "CANARY") || strings.Contains(message, "subscription.invalid") {
			t.Fatalf("unsafe panic: %v", recovered)
		}
	}()
	grpcFatal("https://subscription.invalid/sub?token=PANIC_CANARY")
}

func TestNestedTypedURLIsEntirelyRedacted(t *testing.T) {
	parsed, err := url.Parse("https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?x=QUERY_CANARY#FRAGMENT_CANARY")
	if err != nil {
		t.Fatal(err)
	}
	got := rawObject(t, redactValue(map[string]any{"detail": parsed, "port": 443}))
	if got["detail"] != redacted || got["port"] != float64(443) {
		t.Fatalf("nested URL not replaced: %v", got)
	}
}
