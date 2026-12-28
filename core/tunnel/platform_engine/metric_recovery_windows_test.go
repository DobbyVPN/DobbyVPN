package platform_engine

import (
	"errors"
	"fmt"
	"net"
	"strings"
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

func TestMetricLookupErrorRequiresConfirmedRemoval(t *testing.T) {
	old := metricInterfaces
	t.Cleanup(func() { metricInterfaces = old })
	id := windows.GUID{Data1: 42}
	key := metricKeyRoot + id.String()
	missing := fmt.Errorf("lookup: %w", windows.ERROR_FILE_NOT_FOUND)
	var rows []winipcfg.MibIfRow2
	var failure error
	calls := 0
	metricInterfaces = func(winipcfg.MibIfEntryLevel) ([]winipcfg.MibIfRow2, error) {
		calls++
		return rows, failure
	}
	check := func(err error, luid winipcfg.LUID, path string) error {
		return metricLookupError(err, "DobbyVPN-test", 7, luid, path)
	}
	if err := check(windows.ERROR_ACCESS_DENIED, 0, ""); !errors.Is(err, windows.ERROR_ACCESS_DENIED) || calls != 0 {
		t.Fatal("unrelated failure must not trigger inventory or be swallowed")
	}
	rows = []winipcfg.MibIfRow2{{InterfaceIndex: 9, InterfaceLUID: 11}}
	if err := check(missing, 0, ""); err != nil {
		t.Fatalf("removed before LUID lookup: %v", err)
	}
	if err := check(windows.ERROR_NOT_FOUND, 8, ""); err != nil {
		t.Fatalf("removed before GUID lookup: %v", err)
	}
	if err := check(missing, 8, key); err != nil {
		t.Fatalf("removed before interface lookup: %v", err)
	}
	for _, row := range []winipcfg.MibIfRow2{
		{InterfaceIndex: 7}, {InterfaceLUID: 8}, {InterfaceGUID: id},
	} {
		rows[0] = row
		if err := check(missing, 8, key); !errors.Is(err, missing) {
			t.Fatal("ambiguous or renamed interface treated as gone")
		}
	}
	failure = errors.New("inventory unavailable")
	rows = nil
	if err := check(missing, 8, key); !errors.Is(err, failure) || !errors.Is(err, missing) {
		t.Fatal("inventory failure must preserve both errors")
	}
}

func TestWindowsMetricRecoveryContinuesAfterAdapterRemoval(t *testing.T) {
	oldList, oldLookup, oldTable := listWindowsInterfaces, metricLUIDFromIndex, metricInterfaces
	t.Cleanup(func() {
		listWindowsInterfaces, metricLUIDFromIndex, metricInterfaces = oldList, oldLookup, oldTable
	})
	listWindowsInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{
			{Name: windowsAdapterPrefix + strings.Repeat("a", 2*windowsAdapterRandomBytes), Index: 7},
			{Name: windowsAdapterPrefix + strings.Repeat("b", 2*windowsAdapterRandomBytes), Index: 8},
		}, nil
	}
	metricLUIDFromIndex = func(index uint32) (winipcfg.LUID, error) {
		if index == 7 {
			return 0, windows.ERROR_FILE_NOT_FOUND
		}
		return 0, windows.ERROR_ACCESS_DENIED
	}
	metricInterfaces = func(winipcfg.MibIfEntryLevel) ([]winipcfg.MibIfRow2, error) {
		return []winipcfg.MibIfRow2{{InterfaceIndex: 8}}, nil
	}
	err := recoverWindowsMetrics()
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		t.Fatalf("expected only the surviving adapter's error, got %v", err)
	}
}
