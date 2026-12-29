package pkg

import (
	"log"

	"github.com/godbus/dbus/v5"
)

// RequestSync asks the running daemon to perform a sync. It is the implementation of the
// -request-sync client mode: it connects to the system bus, calls the daemon's SyncNow method and
// returns without waiting for the sync to finish; the daemon reports the outcome with a Nickel toast.
func RequestSync() int {
	conn, err := dbus.SystemBus()
	if err != nil {
		log.Println("Failed to connect to system bus:", err)
		return 1
	}
	defer func() {
		//nolint:errcheck
		conn.Close()
	}()
	obj := conn.Object(dbusName, dbusPath)
	call := obj.Call(dbusName+".SyncNow", 0)
	if call.Err != nil {
		log.Println("Failed to request a sync from the daemon:", call.Err)
		notifyNickelMessage(conn, "Nextcloud sync daemon is not running")
		return 1
	}
	log.Println("Sync requested")
	return 0
}
