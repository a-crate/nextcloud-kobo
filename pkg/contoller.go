package pkg

import (
	"context"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	// dbusName is the well-known name owned by the daemon on the system bus. It is also used as the
	// interface name, and it is what the manual sync client (nextcloud-kobo -request-sync) calls.
	dbusName = "com.github.aleskandro.nextcloudkobo"
	// dbusPath is the object path at which the daemon exports its interface.
	dbusPath = dbus.ObjectPath("/nextcloudkobo")
	// nickelDBusName and nickelDBusPath are the NickelDBus service used to show toasts, rescan the
	// library and keep the wireless connection alive.
	nickelDBusName = "com.github.shermp.nickeldbus"
	nickelDBusPath = dbus.ObjectPath("/nickeldbus")
)

type NetworkConnectionReconciler struct {
	conn       *dbus.Conn
	dbusChan   chan *dbus.Signal
	config     *Config
	toastsChan chan string
	// syncRequests is the trigger channel of the sync loop. It is buffered so that requests can be
	// coalesced without ever blocking the caller.
	syncRequests chan struct{}
	// manualSyncPending records whether the next sync was requested manually (menu or -request-sync), so
	// that the user always gets a toast even when nothing changed. Coalesced requests are treated as manual.
	manualSyncPending atomic.Bool
	// The fields below are owned by the sync loop goroutine and must not be accessed elsewhere.
	wg            sync.WaitGroup
	syncCtxCancel context.CancelFunc
}

var networkConnectionFailedErr = fmt.Errorf("network connection failed")

func NewNetworkConnectionReconciler(config *Config, ctx context.Context) *NetworkConnectionReconciler {
	conn, err := dbus.SystemBus()
	if err != nil {
		log.Fatalf("Failed to connect to system bus: %v", err)
	}
	ch := make(chan *dbus.Signal, 10)
	call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0,
		"type='signal',interface='com.github.shermp.nickeldbus',member='wmNetworkConnected',path='/nickeldbus'")
	if call.Err != nil {
		log.Fatalf("Failed to add D-Bus match: %v", call.Err)
	}
	conn.Signal(ch)
	n := &NetworkConnectionReconciler{
		conn:         conn,
		dbusChan:     ch,
		config:       config,
		toastsChan:   make(chan string, 16),
		syncRequests: make(chan struct{}, 1),
	}
	n.exportSyncInterface()
	go n.dispatchMessages(ctx)
	go n.runSyncLoop(ctx)
	return n
}

// exportSyncInterface exposes the daemon's D-Bus interface so that manual sync requests can be sent to
// this process. If the name cannot be owned, the daemon keeps running with network-triggered sync only;
// manual sync clients will report that the daemon is unavailable.
func (n *NetworkConnectionReconciler) exportSyncInterface() {
	reply, err := n.conn.RequestName(dbusName, dbus.NameFlagDoNotQueue)
	if err != nil {
		log.Printf("Failed to request the D-Bus name %s: %v", dbusName, err)
		log.Println("Manual sync requests will not be accepted")
		return
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		log.Printf("The D-Bus name %s is already owned by another process (reply: %d)", dbusName, reply)
		log.Println("Manual sync requests will not be accepted")
		return
	}
	if err := n.conn.Export(n, dbusPath, dbusName); err != nil {
		log.Printf("Failed to export the D-Bus interface %s: %v", dbusName, err)
	}
}

// SyncNow is exported on D-Bus at dbusPath. It requests a fresh sync and returns immediately; the sync
// itself runs asynchronously and its outcome is reported through a Nickel toast.
func (n *NetworkConnectionReconciler) SyncNow() *dbus.Error {
	n.RequestSync()
	return nil
}

// RequestSync asks the sync loop to start a fresh, manually requested sync: the outcome is always
// reported with a toast, even if nothing changed. It never blocks.
func (n *NetworkConnectionReconciler) RequestSync() {
	n.manualSyncPending.Store(true)
	n.requestSync()
}

// requestSync triggers the sync loop without blocking: if a request is already pending, new requests are
// coalesced into it. Network events use it directly; manual requests go through RequestSync.
func (n *NetworkConnectionReconciler) requestSync() {
	select {
	case n.syncRequests <- struct{}{}:
	default:
		// A request is already pending; the sync loop will pick it up.
	}
}

// runSyncLoop owns the sync lifecycle state so that it is only ever accessed from a single goroutine.
// Every request cancels any in-flight sync and starts a fresh one ("restart fresh").
func (n *NetworkConnectionReconciler) runSyncLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			log.Println("[syncLoop] context closed")
			if n.syncCtxCancel != nil {
				n.syncCtxCancel()
			}
			n.wg.Wait()
			return
		case <-n.syncRequests:
			n.startSync(ctx)
		}
	}
}

// startSync cancels any in-flight sync, waits for it to stop, and starts a fresh sync with its
// network keepalive. It must only be called from the sync loop goroutine.
func (n *NetworkConnectionReconciler) startSync(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if n.syncCtxCancel != nil {
		n.syncCtxCancel()
	}
	n.wg.Wait()
	syncCtx, cancel := context.WithCancel(ctx)
	n.syncCtxCancel = cancel
	n.wg.Add(2)
	go func() {
		defer n.wg.Done()
		n.keepNetworkAlive(syncCtx)
	}()
	go func() {
		defer n.wg.Done()
		// Stop the keepalive loop once the sync is over.
		defer cancel()
		manual := n.manualSyncPending.Swap(false)
		n.sync(syncCtx, manual)
		if n.config.AutoUpdate {
			n.updateNow()
		}
	}()
}

func (n *NetworkConnectionReconciler) Run(ctx context.Context) {
	defer func() {
		fmt.Println("Exiting network connection reconciler")
		// godbus closes the registered signal channels itself when the connection is closed, which is
		// what ends the loop when the bus goes away: closing it here again would panic.
		//nolint:errcheck
		n.conn.RemoveSignal(n.dbusChan)
		//nolint:errcheck
		n.conn.Close()
	}()
	for {
		fmt.Println("Listening for network connection signals from Nickel...")
		select {
		case <-ctx.Done():
			fmt.Println("Context done")
			return
		case signal, ok := <-n.dbusChan:
			if !ok {
				log.Println("Signal channel closed")
				return
			}
			if signal == nil {
				log.Println("Received nil signal")
				continue
			}
			fmt.Printf("Received signal: %s\n", signal.Name)
			// Check if the signal is the one we are interested in
			if signal.Name != "com.github.shermp.nickeldbus.wmNetworkConnected" {
				log.Println("Received unexpected signal", signal.Name)
				continue
			}
			n.requestSync()
		}
	}
}

func (n *NetworkConnectionReconciler) keepNetworkAlive(ctx context.Context) {
	ticker := time.NewTicker(time.Second * 30)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Println("[keepNetworkAlive] context closed")
			return
		case <-ticker.C:
			n.connectWirelessSilently()
		}
	}
}

// connectWirelessSilently asks Nickel to bring up the wireless connection without showing the network
// dialog. The keepalive loop uses it to prevent Nickel from dropping the connection while a sync is in
// progress.
func (n *NetworkConnectionReconciler) connectWirelessSilently() {
	obj := n.conn.Object(nickelDBusName, nickelDBusPath)
	call := obj.Call("com.github.shermp.nickeldbus.wfmConnectWirelessSilently", 0)
	if call.Err != nil {
		log.Println("Failed to connect wireless silently", call.Err)
	}
}

func (n *NetworkConnectionReconciler) dispatchMessages(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			log.Println("[dispatchMessages] context closed")
			return
		case message := <-n.toastsChan:
			n.notifyNickel(message)
		}
	}
}

func (n *NetworkConnectionReconciler) rescanBooks() {
	obj := n.conn.Object(nickelDBusName, nickelDBusPath)
	call := obj.Call("com.github.shermp.nickeldbus.pfmRescanBooks", 0)
	if call.Err != nil {
		log.Println("Failed to rescan books", call.Err)
	}
}

func (n *NetworkConnectionReconciler) notifyNickel(message string) {
	notifyNickelMessage(n.conn, message)
	time.Sleep(time.Second * 5)
}

// notifyNickelMessage shows a toast in the Nickel UI, best effort.
func notifyNickelMessage(conn *dbus.Conn, message string) {
	obj := conn.Object(nickelDBusName, nickelDBusPath)
	call := obj.Call("com.github.shermp.nickeldbus.mwcToast", 0, 5000, "NextCloud Kobo Syncer", message)
	if call.Err != nil {
		log.Println("Failed to notify Nickel", call.Err)
	}
}
