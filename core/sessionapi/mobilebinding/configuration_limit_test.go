package mobilebinding

import (
	"context"
	"testing"

	"core/sessionapi"
)

type boundedManager struct {
	fakeManager
	configured, started int
	source              []byte
}

func (m *boundedManager) Configure(_ context.Context, _ string, _ uint64, raw []byte) (sessionapi.ConfigureResult, error) {
	m.configured++
	m.source = raw
	return sessionapi.ConfigureResult{}, nil
}
func (m *boundedManager) Start(_ context.Context, _ string, _ uint64, target sessionapi.StartTarget) (sessionapi.StartResult, error) {
	m.started++
	m.source = target.Source
	return sessionapi.StartResult{}, nil
}
func TestConfigurationLimitsBeforeManagerAndClone(t *testing.T) {
	for _, size := range []int{sessionapi.MaxConfigurationBytes - 1, sessionapi.MaxConfigurationBytes, sessionapi.MaxConfigurationBytes + 1} {
		manager := &boundedManager{}
		binding := &Binding{manager: manager}
		raw := make([]byte, size)
		configured := decodeResponse(t, binding.Configure("s", 0, raw))
		started := decodeResponse(t, binding.StartWithSource("s", 0, "AUTO_SELECT", 0, raw))
		accepted := size <= sessionapi.MaxConfigurationBytes
		if configured.OK != accepted || started.OK != accepted {
			t.Fatalf("size %d: configure=%+v start=%+v", size, configured, started)
		}
		if !accepted && (manager.configured != 0 || manager.started != 0) {
			t.Fatal("oversized input reached manager")
		}
		if accepted {
			raw[0] = 1
			if manager.source[0] != 0 {
				t.Fatal("accepted source was not cloned")
			}
		}
	}
}
func TestStartPreservesEmptyAndAbsentSource(t *testing.T) {
	manager := &boundedManager{}
	binding := &Binding{manager: manager}
	for _, source := range [][]byte{nil, {}} {
		if response := decodeResponse(t, binding.StartWithSource("s", 0, "AUTO_SELECT", 0, source)); !response.OK {
			t.Fatal(response)
		}
		if (source == nil) != (manager.source == nil) {
			t.Fatal("source presence changed")
		}
	}
}
