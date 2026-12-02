package log

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// redacted is the fixed marker replacing URLs, hostnames and IP addresses in
// persisted log text. Ports and protocols are kept.
const redacted = "[redacted]"

// Patterns are applied in order: URLs first (they embed hosts), then bracketed
// and unbracketed IPv6 (colon tokens are validated as addresses, not counted),
// MAC addresses, dotted IPv4, then dotted names.
//
// A dotted token is kept when its last label follows the qualified-type
// convention (an uppercase run and then a lowercase one, as in net.OpError,
// java.io.IOException or javax.net.ssl.SSLHandshakeException), so error kinds
// stay readable. A hostname can be spelled identically to such a type name;
// free text cannot tell them apart, and the readable-error direction is
// chosen deliberately there.
var (
	urlPattern     = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s]+`)
	bracketIPv6    = regexp.MustCompile(`\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?\]`)
	ipv6Token      = regexp.MustCompile(`[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?`)
	macAddress     = regexp.MustCompile(`\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b`)
	dottedIPv4     = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	dottedName     = regexp.MustCompile(`[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+`)
	typeConvention = regexp.MustCompile(`^[A-Z]+[a-z][A-Za-z]*$`)
	lettersOnly    = regexp.MustCompile(`^(?:[A-Za-z]{2,}|[Xx][Nn]--[A-Za-z0-9-]+)$`)
)

// RedactText sanitizes free-form diagnostic text. Structured fields should also
// pass through redactArguments so opaque credentials are removed by field name.
func RedactText(text string) string { return redactText(text) }

var credentialText = regexp.MustCompile(`(?i)(["']?(?:password|passwd|token|access_token|refresh_token|secret|authorization|private_key|privatekey|api_key|apikey)["']?\s*[:=]\s*)(?:Bearer\s+|Basic\s+)?(?:"(?:[^"\\]|\\.)*"|'[^']*'|[^\s,;]+)`)
var endpointText = regexp.MustCompile(`(?i)(\b(?:peer|server|host|hostname|address|endpoint)=)[\pL\pN_-]+(?:\.[\pL\pN_-]+)*(:[0-9]{1,5})?`)

func redactText(text string) string {
	text = credentialText.ReplaceAllString(text, "${1}"+redacted)
	text = urlPattern.ReplaceAllString(text, redacted)
	text = bracketIPv6.ReplaceAllString(text, redacted)
	text = replaceTokens(text, ipv6Token, redactIPv6Token)
	text = macAddress.ReplaceAllString(text, redacted)
	text = dottedIPv4.ReplaceAllString(text, redacted)
	text = dottedName.ReplaceAllStringFunc(text, redactDottedName)
	text = endpointText.ReplaceAllString(text, "${1}"+redacted+"${2}")
	return text
}

// replaceTokens rewrites tokens for which decide returns a replacement. A
// token is only rewritten when the characters on both sides are not part of an
// address, so a match inside a longer identifier is left alone.
func replaceTokens(text string, pattern *regexp.Regexp, decide func(string) (string, bool)) string {
	matches := pattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var builder strings.Builder
	last := 0
	for _, match := range matches {
		start, end := match[0], match[1]
		if start > 0 && addressByte(text[start-1]) || end < len(text) && addressByte(text[end]) {
			continue
		}
		replacement, ok := decide(text[start:end])
		if !ok {
			continue
		}
		builder.WriteString(text[last:start])
		builder.WriteString(replacement)
		last = end
	}
	if last == 0 {
		return text
	}
	builder.WriteString(text[last:])
	return builder.String()
}

func addressByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
		c == ':' || c == '.' || c == '_' || c == '-'
}

// redactIPv6Token validates a colon token with the address parser, so short
// compressed forms such as fe80::1, 3fff::1 and 2001:db8:: redact without an
// arbitrary group count. Invalid tokens (times, ratios) stay unchanged.
func redactIPv6Token(token string) (string, bool) {
	address := strings.TrimRight(token, ".")
	if _, err := netip.ParseAddr(address); err != nil {
		return "", false
	}
	return redacted + token[len(address):], true
}

// redactDottedName redacts hostname-shaped dotted tokens while keeping the
// last label of qualified type names. Numeric trailing labels (versions) and
// non-letter labels are not hostnames and stay unchanged, except ASCII
// internationalized suffixes (xn--…), which are hostname-shaped.
func redactDottedName(token string) string {
	label := token[strings.LastIndex(token, ".")+1:]
	if !lettersOnly.MatchString(label) || typeConvention.MatchString(label) {
		return token
	}
	return redacted
}

// encodeDiagnosticJSON serializes sanitized diagnostic values.
func encodeDiagnosticJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// scrubJSON walks decoded values before serialization so escaping cannot split URLs.
func scrubJSON(value any) (json.RawMessage, error) {
	encoded, err := encodeDiagnosticJSON(value)
	if err != nil {
		return nil, err
	}
	decoded, ok := decodeJSON(encoded)
	if !ok {
		return nil, fmt.Errorf("invalid diagnostic JSON")
	}
	encoded, err = encodeDiagnosticJSON(scrubDecoded(decoded))
	return json.RawMessage(encoded), err
}

// redactValue scrubs strings and composite values through their JSON form (the
// same serialization the slog handler performs), preserving the value's shape.
func redactValue(value any) any {
	switch typed := value.(type) {
	case nil, bool, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, float32, float64:
		return value
	case string:
		return redactText(typed)
	case []byte:
		return redactText(string(typed))
	case *url.URL:
		if typed == nil {
			return nil
		}
		// A URL value's struct JSON form would keep its path and query in clear;
		// its string form is the meaningful one and redacts as a whole URL.
		return redacted
	case url.URL:
		return redacted
	case json.RawMessage:
		if decoded, ok := decodeJSON(typed); ok {
			if encoded, err := scrubJSON(decoded); err == nil {
				return encoded
			}
		}
		return json.RawMessage(`"[redacted]"`)
	default:
		encoded, err := scrubJSON(typed)
		if err != nil {
			return redacted
		}
		return encoded
	}
}

// decodeJSON re-reads already encoded JSON so an escaped query separator
// (\u0026) is restored to a plain & before redaction. Numbers keep their
// literal form.
func decodeJSON(raw json.RawMessage) (any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, false
	}
	return decoded, true
}

func redactArguments(arguments map[string]any) map[string]any {
	if arguments == nil {
		return nil
	}
	scrubbed := make(map[string]any, len(arguments))
	for key, value := range arguments {
		if sensitiveField(key) {
			scrubbed[key] = redacted
		} else {
			scrubbed[key] = redactValue(value)
		}
	}
	return scrubbed
}

// Normalize common JSON, Go and native spellings before comparing field names.
func sensitiveField(key string) bool {
	key = strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(key))
	switch key {
	case "username", "clientsecret", "source", "sourceurl", "url", "uri", "password", "passwd", "token", "accesstoken", "refreshtoken", "secret", "authorization", "proxyauthorization", "privatekey", "presharedkey", "apikey", "credential", "credentials", "host", "hostname", "server", "address", "endpoint", "rawquery", "userinfo":
		return true
	}
	return false
}

func scrubDecoded(value any) any {
	switch v := value.(type) {
	case map[string]any:
		// net/url.URL serializes as a struct when nested in a composite.
		if _, scheme := v["Scheme"]; scheme {
			if _, host := v["Host"]; host {
				if _, query := v["RawQuery"]; query {
					return redacted
				}
			}
		}
		for key, child := range v {
			if sensitiveField(key) {
				v[key] = redacted
			} else {
				v[key] = scrubDecoded(child)
			}
		}
	case []any:
		for i, child := range v {
			v[i] = scrubDecoded(child)
		}
	case string:
		return redactText(v)
	}
	return value
}
