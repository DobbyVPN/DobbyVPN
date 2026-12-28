//go:build windows && !(android || ios)

package platform_engine

import (
	"core/log"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

// Keep a single record on the exact interface's HKLM key. The interface GUID
// and random adapter alias must both match before replaying a snapshot.
const metricMarker = "DobbyVPNPreviousIPv4MetricV1"

const metricKeyRoot = `SYSTEM\CurrentControlSet\Services\Tcpip\Parameters\Interfaces\`

var metricInterfaces = winipcfg.GetIfTable2Ex
var metricLUIDFromIndex = winipcfg.LUIDFromIndex

func metricAdapterPresent(key string) (bool, error) {
	rows, err := metricInterfaces(winipcfg.MibIfEntryNormal)
	if err != nil {
		return false, err
	}
	for i := range rows {
		if metricKeyRoot+rows[i].InterfaceGUID.String() == key {
			return true, nil
		}
	}
	return false, nil
}

func metricKeyFor(luid winipcfg.LUID) (string, error) {
	guid, err := luid.GUID()
	if err != nil {
		return "", err
	}
	return metricKeyRoot + guid.String(), nil
}

func logMetricClose(err error) {
	if err != nil {
		log.Warnf(Category, "[Engine][Windows] metric recovery handle close failed: %v", err)
	}
}

func processCreationTime(h windows.Handle) (int64, error) {
	var created, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	return created.Nanoseconds(), nil
}

func (s metricSnapshot) alive() (bool, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, s.PID)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { logMetricClose(windows.CloseHandle(h)) }()
	created, err := processCreationTime(h)
	if err != nil || created != s.Created {
		return false, err
	}
	status, err := windows.WaitForSingleObject(h, 0)
	return status != windows.WAIT_OBJECT_0, err
}

func (a *windowsAdapterState) saveMetric(m windowsMetric) error {
	path, err := metricKeyFor(a.lastLUID)
	if err != nil {
		return err
	}
	created, err := processCreationTime(windows.CurrentProcess())
	if err != nil {
		return err
	}
	data, err := json.Marshal(metricSnapshot{Name: a.ownedAdapterName, PID: windows.GetCurrentProcessId(), Created: created, Value: &m.value, Automatic: &m.automatic})
	if err != nil {
		return err
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer func() { logMetricClose(key.Close()) }()
	if _, _, err = key.GetBinaryValue(metricMarker); !errors.Is(err, registry.ErrNotExist) {
		if err != nil {
			return err
		}
		return errors.New("unrecovered Windows metric snapshot")
	}
	if writeErr := key.SetBinaryValue(metricMarker, data); writeErr != nil {
		return writeErr
	}
	a.metricKey = path
	return nil
}

func clearWindowsMetric(path string) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.SET_VALUE)
	if err == nil {
		defer func() { logMetricClose(key.Close()) }()
		err = key.DeleteValue(metricMarker)
	}
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}

func recoverWindowsMetrics() error {
	interfaces, err := listWindowsInterfaces()
	if err != nil {
		return err
	}
	var errs []error
	for _, iface := range interfaces {
		suffix, ok := strings.CutPrefix(iface.Name, windowsAdapterPrefix)
		if !ok || len(suffix) != 2*windowsAdapterRandomBytes {
			continue
		}
		if _, err := hex.DecodeString(suffix); err != nil {
			continue
		}
		if iface.Index <= 0 || uint64(iface.Index) > math.MaxUint32 {
			errs = append(errs, errors.New("invalid VPN interface index"))
			continue
		}
		if err := recoverWindowsMetric(iface.Name, uint32(iface.Index)); err != nil {
			errs = append(errs, fmt.Errorf("recover Windows VPN metric: %w", err))
		}
	}
	return errors.Join(errs...)
}

// A failed lookup alone cannot prove removal. Recheck the live table
// with every identity available so far, including a renamed adapter.
// Never clear a registry marker or write a metric on this path.
func metricLookupError(err error, name string, index uint32, luid winipcfg.LUID, path string) error {
	if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) && !errors.Is(err, windows.ERROR_NOT_FOUND) {
		return err
	}
	rows, inventoryErr := metricInterfaces(winipcfg.MibIfEntryNormal)
	if inventoryErr != nil {
		return errors.Join(err, inventoryErr)
	}
	for i := range rows {
		row := &rows[i]
		if row.InterfaceIndex == index || strings.EqualFold(row.Alias(), name) ||
			(luid != 0 && row.InterfaceLUID == luid) ||
			(path != "" && strings.EqualFold(metricKeyRoot+row.InterfaceGUID.String(), path)) {
			return err
		}
	}
	return nil
}

func recoverWindowsMetric(name string, index uint32) error {
	luid, err := metricLUIDFromIndex(index)
	if err != nil {
		return metricLookupError(err, name, index, 0, "")
	}
	path, err := metricKeyFor(luid)
	if err != nil {
		return metricLookupError(err, name, index, luid, "")
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { logMetricClose(key.Close()) }()
	data, _, err := key.GetBinaryValue(metricMarker)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	s, err := decodeMetricSnapshot(data)
	if err != nil {
		return err
	}
	alive, err := s.alive()
	if err != nil {
		return err
	}
	row, err := luid.Interface()
	if err != nil {
		return metricLookupError(err, name, index, luid, path)
	}
	a := windowsAdapterState{lastLUID: luid}
	shouldClear, err := recoverMetric(windowsMetric{value: *s.Value, automatic: *s.Automatic}, s.Name == name && row.Alias() == name, alive, a.readMetric, a.restoreMetric)
	if err != nil || !shouldClear {
		return err
	}
	return clearWindowsMetric(path)
}
