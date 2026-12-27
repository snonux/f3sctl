package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

type fakeExitStatus int

func (s fakeExitStatus) Error() string { return fmt.Sprintf("exit status %d", s) }
func (s fakeExitStatus) ExitCode() int { return int(s) }

// fakeCommands records what the verb ran and answers each call from a table
// keyed by "name arg arg".
type fakeCommands struct {
	ran  []string
	fail map[string]error
	out  map[string]string
}

func (f *fakeCommands) run(name string, args ...string) ([]byte, error) {
	key := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.ran = append(f.ran, key)
	return []byte(f.out[key]), f.fail[key]
}

// install wires the fake in for the duration of one test.
func (f *fakeCommands) install(t *testing.T, carpPresent bool) {
	t.Helper()
	prevRun, prevStat := runCommand, statCARPScript
	runCommand = f.run
	statCARPScript = func(path string) (os.FileInfo, error) {
		if !carpPresent {
			return nil, &os.PathError{Op: "stat", Path: path, Err: os.ErrNotExist}
		}
		return nil, nil
	}
	t.Cleanup(func() { runCommand, statCARPScript = prevRun, prevStat })
}

// TestCARPQuiesceStopsDevdAndAutoFailback pins what the verb actually does on
// a CARP member. devd is the load-bearing one: with it running, a state change
// mid-shutdown runs carpcontrol.sh and starts NFS on a host that is going
// down, which is the 2026-08-08 wedge this whole verb exists to prevent.
func TestCARPQuiesceStopsDevdAndAutoFailback(t *testing.T) {
	f := &fakeCommands{}
	f.install(t, true)

	if err := runCARPQuiesce(); err != nil {
		t.Fatalf("runCARPQuiesce: %v", err)
	}

	want := []string{
		"service cron status",
		"service cron stop",
		"service devd status",
		"service devd stop",
	}
	if strings.Join(f.ran, "|") != strings.Join(want, "|") {
		t.Errorf("ran %v, want %v", f.ran, want)
	}
}

// TestCARPQuiesceIsANoOpWithoutTheCARPScript pins that f3 and f2 -- which are
// not in the pair -- are cheap no-ops rather than failures. The engine asks
// every host, so a failure here would abort a perfectly good shutdown.
func TestCARPQuiesceIsANoOpWithoutTheCARPScript(t *testing.T) {
	f := &fakeCommands{}
	f.install(t, false)

	if err := runCARPQuiesce(); err != nil {
		t.Fatalf("runCARPQuiesce on a non-CARP host: %v", err)
	}
	if len(f.ran) != 0 {
		t.Errorf("a non-CARP host ran %v, want nothing", f.ran)
	}
}

func TestCARPQuiesceFailsWhenScriptCannotBeInspected(t *testing.T) {
	f := &fakeCommands{}
	f.install(t, true)
	statCARPScript = func(path string) (os.FileInfo, error) {
		return nil, &os.PathError{Op: "stat", Path: path, Err: os.ErrPermission}
	}

	if err := runCARPQuiesce(); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("got %v, want CARP script permission error", err)
	}
	if len(f.ran) != 0 {
		t.Errorf("ran %v before establishing CARP membership", f.ran)
	}
}

// TestCARPQuiesceSucceedsWhenDevdIsAlreadyStopped pins that "the thing I
// wanted stopped is stopped" is success. service(8) exits non-zero for a
// stopped daemon, and treating that as an error would send the whole rack
// down the slow sequential path for no reason at all.
func TestCARPQuiesceSucceedsWhenDevdIsAlreadyStopped(t *testing.T) {
	f := &fakeCommands{
		fail: map[string]error{"service devd status": fakeExitStatus(1)},
		out:  map[string]string{"service devd status": "devd is not running.\n"},
	}
	f.install(t, true)

	if err := runCARPQuiesce(); err != nil {
		t.Fatalf("runCARPQuiesce with devd already stopped: %v", err)
	}
	if !slices.Contains(f.ran, "service devd status") {
		t.Errorf("ran %v, want service devd status", f.ran)
	}
	if slices.Contains(f.ran, "service devd stop") {
		t.Error("stopped devd although it was not running")
	}
}

func TestCARPQuiesceFailsWhenDevdStatusIsUnknown(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		out  string
	}{
		{"launch failed", exec.ErrNotFound, ""},
		{"ambiguous exit", fakeExitStatus(1), ""},
		{"wrong daemon", fakeExitStatus(1), "cron is not running."},
		{"extra diagnostic", fakeExitStatus(1), "cannot read pidfile\ndevd is not running."},
		{"unexpected exit", fakeExitStatus(2), "devd is not running."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeCommands{
				fail: map[string]error{"service devd status": tt.err},
				out:  map[string]string{"service devd status": tt.out},
			}
			f.install(t, true)

			err := runCARPQuiesce()
			if !errors.Is(err, tt.err) {
				t.Fatalf("got %v, want devd status error %v", err, tt.err)
			}
			if !strings.Contains(err.Error(), "devd") || !strings.Contains(err.Error(), tt.out) {
				t.Errorf("error %q must name devd and include output %q", err, tt.out)
			}
		})
	}
}

func TestCARPQuiesceToleratesUnknownCronStatus(t *testing.T) {
	f := &fakeCommands{fail: map[string]error{"service cron status": exec.ErrNotFound}}
	f.install(t, true)

	if err := runCARPQuiesce(); err != nil {
		t.Fatalf("runCARPQuiesce: %v", err)
	}
	if !slices.Contains(f.ran, "service devd stop") {
		t.Errorf("ran %v, want devd stopped despite unknown cron status", f.ran)
	}
}

// A failed devd stop must also force an ordered shutdown.
func TestCARPQuiesceFailsWhenDevdCannotBeStopped(t *testing.T) {
	f := &fakeCommands{fail: map[string]error{
		"service devd stop": fmt.Errorf("exit status 1"),
	}}
	f.install(t, true)

	err := runCARPQuiesce()
	if err == nil {
		t.Fatal("a devd that could not be stopped must be an error")
	}
	if !strings.Contains(err.Error(), "devd") {
		t.Errorf("error %q does not name devd", err)
	}
}

// TestCARPQuiesceToleratesCronFailure pins the other direction: with devd
// stopped, a promotion changes no services, so a cron that refuses to stop is
// a warning rather than a reason to slow the shutdown down.
func TestCARPQuiesceToleratesCronFailure(t *testing.T) {
	f := &fakeCommands{fail: map[string]error{
		"service cron stop": fmt.Errorf("exit status 1"),
	}}
	f.install(t, true)

	if err := runCARPQuiesce(); err != nil {
		t.Fatalf("runCARPQuiesce: %v", err)
	}
	if !slices.Contains(f.ran, "service devd stop") {
		t.Errorf("ran %v, want the devd stop to have gone ahead anyway", f.ran)
	}
}

// TestCARPQuiesceNeverWritesTheAutoFailbackBlockFile pins a trap worth a test
// of its own: `carp auto-failback disable` is the documented way to hold
// failback off, but it works by creating a file on the NFS dataset, which
// outlives the reboot. A shutdown that used it would disable auto-failback
// permanently.
func TestCARPQuiesceNeverWritesTheAutoFailbackBlockFile(t *testing.T) {
	f := &fakeCommands{}
	f.install(t, true)

	if err := runCARPQuiesce(); err != nil {
		t.Fatalf("runCARPQuiesce: %v", err)
	}
	for _, ran := range f.ran {
		if strings.Contains(ran, "auto-failback") {
			t.Errorf("ran %q: the block file it creates survives the reboot", ran)
		}
	}
}
