//go:build android

package dobbyvpn

import (
	"sync"

	"core/diagnostics"
	"core/log"
)

var (
	loggerInitMu sync.Mutex
	loggerReady  bool
)

func initializeLogger(path string) string {
	loggerInitMu.Lock()
	defer loggerInitMu.Unlock()
	if loggerReady {
		return ""
	}
	if err := diagnostics.MigrateLegacy(path, nil); err != nil {
		return err.Error()
	}
	if err := diagnostics.CaptureStderr(path, path); err != nil {
		return err.Error()
	}
	if err := log.SetAppenderPath(path); err != nil {
		return err.Error()
	}
	diagnostics.SetRole(diagnostics.RoleAndroid)
	loggerReady = true
	log.Infof("android_exports", "Go app logger initialized")
	return ""
}

// AppendAndroidRecord shares the stderr owner's generation lock with native producers.
func AppendAndroidRecord(path, record string) error {
	writer, err := diagnostics.OpenAppender(path)
	if err != nil {
		return err
	}
	defer writer.Close()
	_, err = writer.Write([]byte(record))
	return err
}
