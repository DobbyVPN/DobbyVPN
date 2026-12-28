package platform_engine

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

func TestWindowsMetricRemovalRequiresGUIDAbsence(t *testing.T) {
	previous, old := adapter, metricInterfaces
	t.Cleanup(func() { adapter = previous; metricInterfaces = old })
	id := windows.GUID{Data1: 42}
	adapter = windowsAdapterState{metricKey: metricKeyRoot + id.String()}
	rows := []winipcfg.MibIfRow2{{InterfaceGUID: id}}
	var failure error
	metricInterfaces = func(winipcfg.MibIfEntryLevel) ([]winipcfg.MibIfRow2, error) { return rows, failure }
	if present, err := windowsAdapterPresent("old-name"); !present || err != nil {
		t.Fatal("lost renamed adapter")
	}
	rows[0].InterfaceGUID.Data1++
	if present, err := windowsAdapterPresent("old-name"); present || err != nil {
		t.Fatal("matched replacement adapter")
	}
	failure = errors.New("inventory unavailable")
	if _, err := windowsAdapterPresent("old-name"); !errors.Is(err, failure) {
		t.Fatal("lost inventory error")
	}
}
