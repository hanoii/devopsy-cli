package setup

import "path/filepath"

// The units of the server's ordered shutdown: the stop's, ordered after docker.service so
// systemd runs its stop before Docker's at a shutdown, and the start's, wanted by docker.service
// so it runs after each start of Docker (internals/server-setup.md, Shutdown).
const (
	ShutdownUnit = "devopsy-shutdown.service"
	BootUnit     = "devopsy-boot.service"
)

// BootUnitLink enables BootUnit, a stop's check that a start follows it: one disabled by hand
// counts at once.
const BootUnitLink = unitDir + "/docker.service.wants/" + BootUnit

// ShutdownRecordFile is the record of what a shutdown stopped, beside server.yaml: container
// ids, one a line, which the start after Docker's starts again and then removes.
const ShutdownRecordFile = "shutdown-stopped"

// ShutdownRecordPath is ShutdownRecordFile beside configFile's directory, "" with none.
func ShutdownRecordPath(configFile string) string {
	if configFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configFile), ShutdownRecordFile)
}
