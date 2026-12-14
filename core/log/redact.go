package log

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"

	"core/diagnostics"
)

// encodeDiagnosticJSON encodes a value the way the diagnostic handler needs it
// before text redaction. JSON's default HTML escaping turns & into \u0026,
// which would cut a URL at its first query separator; disabling it keeps the
// URL a single text token that redacts as a whole.
func encodeDiagnosticJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// scrubJSON encodes value and redacts the encoded text, for values that are
// retained as JSON and also rendered in records.
func scrubJSON(value any) (json.RawMessage, error) {
	encoded, err := encodeDiagnosticJSON(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(diagnostics.RedactText(string(encoded))), nil
}

// redactValue scrubs strings and composite values through their JSON form (the
// same serialization the slog handler performs), preserving the value's shape.
func redactValue(value any) any {
	switch typed := value.(type) {
	case nil, bool, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, float32, float64:
		return value
	case string:
		return diagnostics.RedactText(typed)
	case []byte:
		return diagnostics.RedactText(string(typed))
	case *url.URL:
		if typed == nil {
			return nil
		}
		// A URL value's struct JSON form would keep its path and query in clear;
		// its string form is the meaningful one and redacts as a whole URL.
		return diagnostics.RedactText(typed.String())
	case url.URL:
		return diagnostics.RedactText(typed.String())
	case json.RawMessage:
		if decoded, ok := decodeJSON(typed); ok {
			if encoded, err := scrubJSON(decoded); err == nil {
				return encoded
			}
		}
		return json.RawMessage(diagnostics.RedactText(string(typed)))
	default:
		encoded, err := scrubJSON(typed)
		if err != nil {
			return diagnostics.RedactText(fmt.Sprintf("%v", typed))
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
		scrubbed[key] = redactValue(value)
	}
	return scrubbed
}
