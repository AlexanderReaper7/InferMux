// Package gamemode asks Feral GameMode, on the user's session bus, to treat a
// process as a game until it is told otherwise (0024, 7). GameMode applies
// its settings while it has a game, and runs the host's own start and end
// hooks; strix's night cooling reads its client count.
package gamemode

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/godbus/dbus/v5"
)

const (
	name  = "com.feralinteractive.GameMode"
	path  = "/com/feralinteractive/GameMode"
	iface = "com.feralinteractive.GameMode"
)

// Register asks GameMode to count pid as a game on behalf of this process.
// end takes the game back and closes the connection; it is never nil, so a
// caller can defer it whatever err says. err is why GameMode was not asked
// or refused: no session bus, no GameMode, or its answer.
func Register(pid int) (end func(), err error) {
	end = func() {}
	addr, err := sessionAddress()
	if err != nil {
		return end, err
	}
	conn, err := dbus.Connect(addr)
	if err != nil {
		return end, err
	}
	obj := conn.Object(name, path)
	caller := int32(os.Getpid())
	var status int32
	if err := obj.Call(iface+".RegisterGameByPID", 0, caller, int32(pid)).Store(&status); err != nil {
		conn.Close()
		return end, err
	}
	if status != 0 {
		conn.Close()
		return end, fmt.Errorf("GameMode refused process %d (status %d)", pid, status)
	}
	return func() {
		obj.Call(iface+".UnregisterGameByPID", 0, caller, int32(pid))
		conn.Close()
	}, nil
}

// sessionAddress is the session bus's address, from the environment or the
// user's runtime directory. Never dbus-launch: a session without a bus has
// no GameMode to ask.
func sessionAddress() (string, error) {
	if addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); addr != "" {
		return addr, nil
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		bus := filepath.Join(dir, "bus")
		if _, err := os.Stat(bus); err == nil {
			return "unix:path=" + bus, nil
		}
	}
	return "", fmt.Errorf("no session bus")
}
