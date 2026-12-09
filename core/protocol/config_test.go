package protocol

import (
	"reflect"
	"testing"
)

func TestCloneFieldsSeparatesNestedAttemptSettings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"nested-settings", func(attempt map[string]any) {
			attempt["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["servers"].([]any)[0] = "attempt"
		}},
		{"endpoint-array", func(attempt map[string]any) {
			attempt["endpoint"].(map[string]any)["addresses"].([]any)[0] = "192.0.2.2:443"
		}},
		{"literal-baseline", func(map[string]any) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accepted := map[string]any{
				"outbounds": []map[string]any{{"settings": map[string]any{"servers": []any{"original"}}}},
				"endpoint":  map[string]any{"addresses": []string{"192.0.2.1:443"}},
			}
			snapshot := CloneFields(accepted)
			attempt := CloneFields(accepted)
			wantAccepted := map[string]any{
				"outbounds": []map[string]any{{"settings": map[string]any{"servers": []any{"original"}}}},
				"endpoint":  map[string]any{"addresses": []string{"192.0.2.1:443"}},
			}
			wantSnapshot := map[string]any{
				"outbounds": []any{map[string]any{"settings": map[string]any{"servers": []any{"original"}}}},
				"endpoint":  map[string]any{"addresses": []any{"192.0.2.1:443"}},
			}
			tc.mutate(attempt)
			if !reflect.DeepEqual(accepted, wantAccepted) {
				t.Errorf("accepted mutated: got %#v, want %#v", accepted, wantAccepted)
			}
			if !reflect.DeepEqual(snapshot, wantSnapshot) {
				t.Errorf("snapshot mutated: got %#v, want %#v", snapshot, wantSnapshot)
			}
		})
	}
}
