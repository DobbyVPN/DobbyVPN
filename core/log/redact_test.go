package log

import (
	"core/diagnostics"
	"encoding/json"
	"fmt"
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
			name:  "incomplete json escaped query separator",
			input: `{"message":"https://example.test/sub?id=1\u0026token=SYNTHETIC_SECRET`,
			want:  `{"message":"[redacted]`,
		},
		{
			name:  "incomplete json escaped url slashes",
			input: `{"message":"https:\/\/example.test\/sub?token=SYNTHETIC_SECRET`,
			want:  `{"message":"[redacted]`,
		},
		{
			name:  "quoted url with escaped quote",
			input: `Get "https://example.test/sub?q=\"&token=SYNTHETIC_SECRET": connection refused`,
			want:  `Get "[redacted]": connection refused`,
		},
		{
			name:  "quoted url with escaped backslash",
			input: `Get "https://example.test/sub?q=\\&token=SYNTHETIC_SECRET": connection refused`,
			want:  `Get "[redacted]": connection refused`,
		},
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
			name:  "capitalized dns suffix",
			input: "lookup customer-token.Com: no such host (DNS_ERROR)",
			want:  "lookup [redacted]: no such host (DNS_ERROR)",
		},
		{
			name:  "capitalized tls suffixes",
			input: "TLS x509: certificate is valid for cert-secret.Org, not customer-token.Com (TLS_ERROR)",
			want:  "TLS x509: certificate is valid for [redacted], not [redacted] (TLS_ERROR)",
		},
		{
			name:  "uppercase hostname keeps port",
			input: "server=customer-token.COM:443",
			want:  "server=[redacted]:443",
		},
		{
			name:  "qualified failure with capitalized dns suffix",
			input: "net.OpError: lookup customer-token.Com: no such host (DNS_ERROR)",
			want:  "net.OpError: lookup [redacted]: no such host (DNS_ERROR)",
		},
		{
			name:  "failure type suffixes stay readable",
			input: "net.Error java.lang.Exception pkg.IOError",
			want:  "net.Error java.lang.Exception pkg.IOError",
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
			if got := diagnostics.RedactText(test.input); got != test.want {
				t.Errorf("diagnostics.RedactText(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

type unsupportedSensitiveValue struct {
	Text        string
	Unsupported chan int
}

func (value unsupportedSensitiveValue) String() string { return value.Text }

func TestRedactValueEncodedJSON(t *testing.T) {
	const link = "https://example.test/sub?token=SYNTHETIC_SECRET&id=7"

	t.Run("map value", func(t *testing.T) {
		decoded := rawObject(t, redactValue(map[string]any{"source": link, "port": 8443}))
		if decoded["source"] != "[redacted]" {
			t.Errorf("source = %v, want %q", decoded["source"], "[redacted]")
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
		if decoded["source"] != "[redacted]" {
			t.Errorf("source = %v, want %q", decoded["source"], "[redacted]")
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
		if nested["link"] != "[redacted]" {
			t.Errorf("link = %v, want %q", nested["link"], "[redacted]")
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
		if decoded["source"] != "[redacted]" {
			t.Errorf("source = %v, want %q", decoded["source"], "[redacted]")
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
		if got := redactValue(*parsed); got != "[redacted]" {
			t.Errorf("redactValue(URL) = %v, want %q", got, "[redacted]")
		}
	})

	t.Run("unsupported value redacts sensitive string", func(t *testing.T) {
		value := unsupportedSensitiveValue{Text: link, Unsupported: make(chan int)}
		original := value
		got := fmt.Sprint(redactValue(&value))
		if strings.Contains(got, "SYNTHETIC_SECRET") {
			t.Errorf("fallback exposed synthetic secret: %s", got)
		}
		if value != original {
			t.Error("redactValue changed the original unsupported value")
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
	if !strings.Contains(text, "[redacted]") {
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
	if strings.Contains(retained, "SYNTHETIC_SECRET") || !strings.Contains(retained, "[redacted]") {
		t.Errorf("retained policy = %s", retained)
	}
	if strings.Contains(detail, "SYNTHETIC_SECRET") || !strings.Contains(detail, "[redacted]") {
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
