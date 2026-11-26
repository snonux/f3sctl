package agent

import (
	"errors"
	"slices"
	"testing"
)

const (
	listStopped = "NAME   DATASTORE  LOADER  CPU  MEMORY  VNC  AUTO  STATE\n" +
		"rocky  default    uefi    4    14G     -    No    Stopped\n"
	listRunning = "NAME   DATASTORE  LOADER  CPU  MEMORY  VNC  AUTO  STATE\n" +
		"rocky  default    uefi    4    14G     -    No    Running (4242)\n"
)

// TestVMStartStartsAStoppedGuest: the guest is off, so the verb starts it.
func TestVMStartStartsAStoppedGuest(t *testing.T) {
	f := &fakeCommands{out: map[string]string{"vm list": listStopped}}
	f.install(t, false)

	if err := runVMStart(); err != nil {
		t.Fatalf("runVMStart: %v", err)
	}
	if !slices.Contains(f.ran, "vm start rocky") {
		t.Fatalf("ran %v, want vm start rocky", f.ran)
	}
}

// TestVMStartIsANoOpWhenTheGuestRuns: the engine re-sends the verb, and a
// host may still autostart the guest, so a running guest is success and no
// second `vm start` is issued.
func TestVMStartIsANoOpWhenTheGuestRuns(t *testing.T) {
	f := &fakeCommands{out: map[string]string{"vm list": listRunning}}
	f.install(t, false)

	if err := runVMStart(); err != nil {
		t.Fatalf("runVMStart: %v", err)
	}
	if slices.Contains(f.ran, "vm start rocky") {
		t.Fatalf("started a running guest: %v", f.ran)
	}
}

// TestVMStartReportsAFailedStart: a refused start is an error, so the engine
// retries and finally names the host.
func TestVMStartReportsAFailedStart(t *testing.T) {
	f := &fakeCommands{
		out:  map[string]string{"vm list": listStopped},
		fail: map[string]error{"vm start rocky": errors.New("exit 1")},
	}
	f.install(t, false)

	if err := runVMStart(); err == nil {
		t.Fatal("runVMStart succeeded although vm start failed")
	}
}

// TestVMStartFailsWhenVMListFails: without the listing the verb cannot tell
// running from stopped, so it must not guess.
func TestVMStartFailsWhenVMListFails(t *testing.T) {
	f := &fakeCommands{fail: map[string]error{"vm list": errors.New("exit 1")}}
	f.install(t, false)

	if err := runVMStart(); err == nil {
		t.Fatal("runVMStart succeeded although vm list failed")
	}
	if slices.Contains(f.ran, "vm start rocky") {
		t.Fatalf("started without a listing: %v", f.ran)
	}
}

// TestGuestRunningMatchesTheNameExactly: a guest whose name merely starts
// with "rocky" is not the k3s guest.
func TestGuestRunningMatchesTheNameExactly(t *testing.T) {
	list := "NAME DATASTORE LOADER CPU MEMORY VNC AUTO STATE\n" +
		"rocky-test default uefi 1 1G - No Running (1)\n" +
		"rocky default uefi 4 14G - No Stopped\n"
	if guestRunning(list, "rocky") {
		t.Fatal("rocky-test running was taken for rocky running")
	}
}
