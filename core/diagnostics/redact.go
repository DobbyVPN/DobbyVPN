package diagnostics

import (
	"bytes"
	"encoding/json"
	"io"
	"net/netip"
	"regexp"
	"strings"
	"unicode/utf8"
)

// redacted is the fixed marker replacing URLs, hostnames and IP addresses in
// persisted log text. Ports and protocols are kept.
const redacted = "[redacted]"

const diagnosticEventKey = "event"

// Patterns are applied in order: URLs first (they embed hosts), then bracketed
// and unbracketed IPv6 (colon tokens are validated as addresses, not counted),
// MAC addresses, dotted IPv4, then dotted names.
//
// A dotted token is kept when its last label follows the failure-type
// convention (an uppercase name ending in Error or Exception, as in net.OpError,
// java.io.IOException or javax.net.ssl.SSLHandshakeException), so error kinds
// stay readable without exempting ordinary capitalized hostname suffixes.
// A hostname can still be spelled identically to such a failure type;
// free text cannot distinguish those tokens.
var (
	urlPattern     = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*:(?:\\?/){2}(?:\\[^\r\n]|[^\s"\\])+`)
	bracketIPv6    = regexp.MustCompile(`\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?\]`)
	ipv6Token      = regexp.MustCompile(`[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?`)
	macAddress     = regexp.MustCompile(`\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b`)
	dottedIPv4     = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	dottedName     = regexp.MustCompile(`[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+`)
	typeConvention = regexp.MustCompile(`^(?:[A-Z][A-Za-z]*)?(?:Error|Exception)$`)
	lettersOnly    = regexp.MustCompile(`^(?:[A-Za-z]{2,}|[Xx][Nn]--[A-Za-z0-9-]+)$`)
)

// RedactText removes sensitive addresses from diagnostic text.
func RedactText(text string) string {
	text = urlPattern.ReplaceAllString(text, redacted)
	text = bracketIPv6.ReplaceAllString(text, redacted)
	text = replaceTokens(text, ipv6Token, redactIPv6Token)
	text = macAddress.ReplaceAllString(text, redacted)
	text = dottedIPv4.ReplaceAllString(text, redacted)
	text = dottedName.ReplaceAllStringFunc(text, redactDottedName)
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

// redactDottedName redacts hostname-shaped dotted tokens while keeping
// qualified failure types ending in Error or Exception. Numeric trailing labels
// (versions) and non-letter labels stay unchanged, except ASCII
// internationalized suffixes (xn--…), which are hostname-shaped.
func redactDottedName(token string) string {
	label := token[strings.LastIndex(token, ".")+1:]
	if !lettersOnly.MatchString(label) || typeConvention.MatchString(label) {
		return token
	}
	return redacted
}

// redactRecord preserves untouched records and producer envelope identifiers.
func redactRecord(record []byte) []byte {
	if !utf8.Valid(record) {
		return redactRawRecord(record)
	}
	decoder := json.NewDecoder(bytes.NewReader(record))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF {
		return redactRawRecord(record)
	}
	redactedValue, changed := redactRecordValue(value, true)
	if !changed {
		return record
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	// Decoded JSON consists only of values supported by the encoder.
	if encoder.Encode(redactedValue) != nil {
		return redactRawRecord(record)
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
}

func redactRawRecord(record []byte) []byte {
	text := string(record)
	if redacted := RedactText(text); redacted != text {
		return []byte(redacted)
	}
	return record
}

func redactRecordValue(value any, root bool) (any, bool) {
	changed := false
	switch typed := value.(type) {
	case string:
		redacted := RedactText(typed)
		return redacted, redacted != typed
	case map[string]any:
		for key, child := range typed {
			// Producer build versions can look like IPv4 addresses.
			if root && (key == "schema" || key == diagnosticEventKey || key == "category" || key == "build") {
				continue
			}
			replacement, childChanged := redactRecordValue(child, false)
			if childChanged {
				typed[key] = replacement
				changed = true
			}
		}
	case []any:
		for index, child := range typed {
			replacement, childChanged := redactRecordValue(child, false)
			if childChanged {
				typed[index] = replacement
				changed = true
			}
		}
	}
	return value, changed
}
