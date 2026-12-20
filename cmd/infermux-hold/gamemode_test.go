package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeGameMode is GameMode's D-Bus interface on a private session bus,
// recording each call as "register <caller> <game>" or "unregister ...".
type fakeGameMode struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeGameMode) RegisterGameByPID(caller, game int32) (int32, *dbus.Error) {
	f.record(fmt.Sprintf("register %d %d", caller, game))
	return 0, nil
}

func (f *fakeGameMode) UnregisterGameByPID(caller, game int32) (int32, *dbus.Error) {
	f.record(fmt.Sprintf("unregister %d %d", caller, game))
	return 0, nil
}

func (f *fakeGameMode) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeGameMode) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// waitFor polls the fake's calls until want is among them.
func (f *fakeGameMode) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range f.log() {
			if c == want {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %q among GameMode's calls %q", want, f.log())
}

// sessionBus starts a private dbus-daemon with the fake GameMode on it and
// returns the bus's address.
func sessionBus(t *testing.T, dir string) (string, *fakeGameMode) {
	t.Helper()
	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("no dbus-daemon on PATH")
	}
	conf := filepath.Join(dir, "bus.conf")
	if err := os.WriteFile(conf, []byte(`<busconfig>
  <type>session</type>
  <listen>unix:path=`+filepath.Join(dir, "bus")+`</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
  </policy>
</busconfig>`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(daemon, "--config-file="+conf, "--nofork", "--print-address")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	addr = strings.TrimSpace(addr)
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fake := &fakeGameMode{}
	if err := conn.Export(fake, "/com/feralinteractive/GameMode", "com.feralinteractive.GameMode"); err != nil {
		t.Fatal(err)
	}
	if reply, err := conn.RequestName("com.feralinteractive.GameMode", 0); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("name not owned: %v %v", reply, err)
	}
	return addr, fake
}

// The command is GameMode's game from its start until its exit, registered
// by infermux-hold itself (0024, 7), with no InferMux running.
func TestHold_TheCommandIsGameModesGameWhileItRuns(t *testing.T) {
	dir, err := os.MkdirTemp("", "hold")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	addr, fake := sessionBus(t, dir)
	pidFile, gate := filepath.Join(dir, "pid"), filepath.Join(dir, "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	// The command writes its PID and runs until the test writes to the FIFO.
	args := []string{"-socket", filepath.Join(dir, "none"), "-timeout", "100ms", "--",
		"/bin/sh", "-c", "echo $$ > " + pidFile + "; read x < " + gate}
	cmd := exec.Command(os.Args[0])
	cmd.Env = []string{"INFERMUX_HOLD_ARGS=" + strings.Join(args, "\x1f"), "DBUS_SESSION_BUS_ADDRESS=" + addr}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var pid int
	deadline := time.Now().Add(10 * time.Second)
	for pid == 0 && time.Now().Before(deadline) {
		b, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("the command did not start")
	}
	registered := fmt.Sprintf("register %d %d", cmd.Process.Pid, pid)
	fake.waitFor(t, registered)
	for _, c := range fake.log() {
		if strings.HasPrefix(c, "unregister") {
			t.Fatalf("unregistered while the command runs: %q", fake.log())
		}
	}
	if err := os.WriteFile(gate, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got, want := fake.log(), []string{registered, fmt.Sprintf("unregister %d %d", cmd.Process.Pid, pid)}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("GameMode's calls %q, want %q", got, want)
	}
}

// Each game Steam starts is GameMode's game, by its reaper, until the
// reaper exits (0024, 7).
func TestHold_EachSteamGameIsGameModesGameUntilItExits(t *testing.T) {
	dir, err := os.MkdirTemp("", "hold")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	addr, fake := sessionBus(t, dir)
	root := filepath.Join(dir, "steam")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	reaper := filepath.Join(root, "ubuntu12_32", "reaper")
	if err := os.MkdirAll(filepath.Dir(reaper), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reaper, b, 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"-socket", filepath.Join(dir, "none"), "-timeout", "100ms", "-steam", root}
	hold := exec.Command(os.Args[0])
	hold.Env = []string{"INFERMUX_HOLD_ARGS=" + strings.Join(args, "\x1f"), "DBUS_SESSION_BUS_ADDRESS=" + addr}
	stderr, err := hold.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { hold.Process.Kill(); hold.Wait() }()
	lines := bufio.NewScanner(stderr)
	for lines.Scan() && !strings.Contains(lines.Text(), "holding the card") {
	}
	go func() {
		for lines.Scan() {
		}
	}()

	game := exec.Command(reaper, "SteamLaunch", "AppId=42", "--", "game")
	in, err := game.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := game.Start(); err != nil {
		t.Fatal(err)
	}
	registered := fmt.Sprintf("register %d %d", hold.Process.Pid, game.Process.Pid)
	fake.waitFor(t, registered)
	in.Close()
	game.Wait()
	fake.waitFor(t, fmt.Sprintf("unregister %d %d", hold.Process.Pid, game.Process.Pid))
}
