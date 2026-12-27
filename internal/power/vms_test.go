package power

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"git.buetow.org/f3sctl/internal/config"
	"git.buetow.org/f3sctl/internal/inventory"
	"git.buetow.org/f3sctl/internal/powertest"
)

// sshAnswers is a ProbeBackend whose sshd answers for the named hosts only.
// Ping never answers: the guest start keys on SSH alone.
type sshAnswers struct {
	mu sync.Mutex
	up map[string]bool
}

func newSSHAnswers(names ...string) *sshAnswers {
	s := &sshAnswers{up: map[string]bool{}}
	for _, n := range names {
		s.up[n] = true
	}
	return s
}

func (*sshAnswers) Ping(context.Context, string) (up, known bool) { return false, true }

func (s *sshAnswers) SSH(_ context.Context, h inventory.Host) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.up[h.Name]
}

// vmTestEngine is testEngine with fake fans, power and probe backends and
// fast polling, so a wake's guest start runs in milliseconds.
func vmTestEngine(t *testing.T, sshUp ...string) (*Engine, *fakePower) {
	t.Helper()
	eng := testEngineFullInventory(t, powertest.NewFakeShelly(t, false))
	eng.fans = &fakeFans{}
	pw := &fakePower{}
	eng.power = pw
	eng.probe = newSSHAnswers(sshUp...)
	eng.vmPollEvery = time.Millisecond
	eng.hostRewakeEvery = time.Millisecond
	eng.cfg.UnmuteTimeout = config.Duration(200 * time.Millisecond)
	eng.monitor = nil // Build the real monitor lazily over the fake power backend and test inventory.
	return eng, pw
}

// vmStarts returns the hosts vm-start was sent to, sorted.
func vmStarts(pw *fakePower) []string {
	var out []string
	for _, c := range pw.verbCalls() {
		if host, ok := strings.CutPrefix(c, vmStartVerb+":"); ok {
			out = append(out, host)
		}
	}
	return out
}

// untilVMStarts scripts the Gogios wait for a wake: it returns once vm-start
// has reached want hosts (the guests are up, so r0/r1/r2 would answer), or
// fails the wait as an incomplete cluster after a second -- so a wake that
// never starts a guest fails the test instead of hanging it.
func untilVMStarts(pw *fakePower, want int) func(context.Context, io.Writer, func()) error {
	return func(ctx context.Context, _ io.Writer, _ func()) error {
		deadline := time.After(time.Second)
		for len(vmStarts(pw)) < want {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-deadline:
				return clusterNeverAnswered("r0", "r1", "r2")
			case <-time.After(time.Millisecond):
			}
		}
		return nil
	}
}

// TestOnStartsTheK3sGuests: the k3s hosts no longer autostart r0/r1/r2, so a
// plain wake must send vm-start to f0 and f1 once their sshd answers -- and
// never to f3, where it would start the unrelated "rocky" VM next to r2.
func TestOnStartsTheK3sGuests(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f1", "f3")
	eng.monitor = &fakeMonitor{unmuteGogios: untilVMStarts(pw, 2)}

	if err := eng.On(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatalf("On: %v", err)
	}
	if got := strings.Join(vmStarts(pw), ","); got != "f0,f1" {
		t.Errorf("vm-start sent to %q, want f0,f1", got)
	}
}

// TestOnAllStartsNoGuestOnF2OrF3: f2 is not a k3s host and f3 autostarts r2, so
// `power all on` wakes both but never sends them vm-start.
func TestOnAllStartsNoGuestOnF2OrF3(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f1", "f2", "f3")
	eng.monitor = &fakeMonitor{unmuteGogios: untilVMStarts(pw, 2)}

	if err := eng.OnAll(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatalf("OnAll: %v", err)
	}
	if got := strings.Join(vmStarts(pw), ","); got != "f0,f1" {
		t.Errorf("vm-start sent to %q, want f0,f1 and never f2 or f3", got)
	}
	if got := pw.wakeCalls(); len(got) != 4 {
		t.Errorf("Wake calls = %v, want all four f-hosts woken", got)
	}
}

// TestOnNamesTheHostWhoseGuestNeverStarted: a host that never boots leaves
// its guest off; the wake fails through the Gogios wait as before, and the
// log says which guest was never started and how to finish.
func TestOnNamesTheHostWhoseGuestNeverStarted(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f3") // f1 never answers
	eng.monitor = &fakeMonitor{unmuteGogios: func(context.Context, io.Writer, func()) error {
		deadline := time.Now().Add(time.Second)
		for len(vmStarts(pw)) < 1 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		return clusterNeverAnswered("r1")
	}}

	var log bytes.Buffer
	if err := eng.On(context.Background(), &log); err == nil {
		t.Fatal("On succeeded with r1 missing")
	}
	if !strings.Contains(log.String(), "never started on f1") ||
		!strings.Contains(log.String(), "f3sctl power vms on") {
		t.Errorf("log does not name f1's unstarted guest and the fix:\n%s", log.String())
	}
}

func TestOnHostsOnlySkipsGuestStartsAndLeavesMonitoringUnchanged(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f1", "f3")
	mon := &fakeMonitor{}
	eng.monitor = mon

	var log bytes.Buffer
	if err := eng.OnHostsOnly(context.Background(), &log); err != nil {
		t.Fatalf("OnHostsOnly: %v", err)
	}
	if got := vmStarts(pw); len(got) != 0 {
		t.Errorf("vm-start sent to %v, want none", got)
	}
	if got := mon.callsList(); len(got) != 0 {
		t.Errorf("monitor calls = %v, want Gogios left alone", got)
	}
	if got := pw.wakeCalls(); strings.Join(got, ",") != "f0,f1,f3" {
		t.Errorf("Wake calls = %v, want f0,f1,f3", got)
	}
	for _, want := range []string{
		"Skipping explicit guest starts", "Gogios monitoring unchanged",
		"Waiting for the hosts to answer SSH", "All hosts answer SSH", "f3sctl power vms on",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log missing %q:\n%s", want, log.String())
		}
	}
	for _, claim := range []string{"guests stay off", "guests are off", "stays muted"} {
		if strings.Contains(log.String(), claim) {
			t.Errorf("log claims an unverified state %q:\n%s", claim, log.String())
		}
	}
}

// TestOnHostsOnlyFailsNamingASilentHost: a host that never answers is
// re-woken while silent and named once the wait runs out.
func TestOnHostsOnlyFailsNamingASilentHost(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f3")

	err := eng.OnHostsOnly(context.Background(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "f1") || strings.Contains(err.Error(), "f0") {
		t.Fatalf("OnHostsOnly err = %v, want an incomplete wake naming f1 only", err)
	}
	var f1Wakes int
	for _, h := range pw.wakeCalls() {
		if h == "f1" {
			f1Wakes++
		}
	}
	if f1Wakes < 2 {
		t.Errorf("f1 woken %d times, want its packet re-sent while silent", f1Wakes)
	}
}

// TestStartVMsStartsEveryGuestThenUnmutes: `power vms on` on hosts that are
// up starts each guest, then waits for the cluster and un-mutes.
func TestStartVMsStartsEveryGuestThenUnmutes(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f1", "f3")
	mon := &fakeMonitor{}
	eng.monitor = mon

	if err := eng.StartVMs(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatalf("StartVMs: %v", err)
	}
	if got := strings.Join(vmStarts(pw), ","); got != "f0,f1" {
		t.Errorf("vm-start sent to %q, want f0,f1", got)
	}
	if got := mon.callsList(); len(got) != 1 || got[0] != "unmute-gogios" {
		t.Errorf("monitor calls = %v, want one wait-then-un-mute", got)
	}
	if got := pw.wakeCalls(); len(got) != 0 {
		t.Errorf("Wake calls = %v, want none: vms on never wakes a host", got)
	}
}

// TestStartVMsNeedsTheAutostartingHostToo: f3 gets no vm-start, but r2 cannot
// answer while f3 is off, so `power vms on` still refuses.
func TestStartVMsNeedsTheAutostartingHostToo(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f1")
	eng.monitor = &fakeMonitor{}

	err := eng.StartVMs(context.Background(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "f3") {
		t.Fatalf("StartVMs err = %v, want a refusal naming f3", err)
	}
	if got := vmStarts(pw); len(got) != 0 {
		t.Errorf("vm-start sent to %v, want none", got)
	}
}

// TestStartVMsRefusesWhileAHostIsDown: a host that does not answer cannot
// start its guest, so nothing is started and Gogios is not touched.
func TestStartVMsRefusesWhileAHostIsDown(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f3")
	mon := &fakeMonitor{}
	eng.monitor = mon

	err := eng.StartVMs(context.Background(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "f1") || !strings.Contains(err.Error(), "power on") {
		t.Fatalf("StartVMs err = %v, want a refusal naming f1 and `power on`", err)
	}
	if got := vmStarts(pw); len(got) != 0 {
		t.Errorf("vm-start sent to %v, want none", got)
	}
	if got := mon.callsList(); len(got) != 0 {
		t.Errorf("monitor calls = %v, want none", got)
	}
}

// TestStartVMsKeepsTheMuteWhenAGuestFails: a guest that will not start ends
// the run with Gogios still muted and the host named.
func TestStartVMsKeepsTheMuteWhenAGuestFails(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0", "f1", "f3")
	pw.agentVerbErr = map[string]error{"f1": errors.New("vm start rocky: exit status 1")}
	mon := &fakeMonitor{}
	eng.monitor = mon

	err := eng.StartVMs(context.Background(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "f1") || !strings.Contains(err.Error(), "muted") {
		t.Fatalf("StartVMs err = %v, want f1 named and the mute kept", err)
	}
	if got := mon.callsList(); len(got) != 0 {
		t.Errorf("monitor calls = %v, want none", got)
	}
}

// TestOnHostStartsTheGuestOfAK3sHostOnly: `power f1 on` starts r1 once f1
// answers; `power f2 on` and `power f3 on` (r2 autostarts) are the packet alone.
func TestOnHostStartsTheGuestOfAK3sHostOnly(t *testing.T) {
	eng, pw := vmTestEngine(t, "f1", "f2", "f3")

	if err := eng.OnHost(context.Background(), &bytes.Buffer{}, "f1"); err != nil {
		t.Fatalf("OnHost f1: %v", err)
	}
	if err := eng.OnHost(context.Background(), &bytes.Buffer{}, "f2"); err != nil {
		t.Fatalf("OnHost f2: %v", err)
	}
	if err := eng.OnHost(context.Background(), &bytes.Buffer{}, "f3"); err != nil {
		t.Fatalf("OnHost f3: %v", err)
	}
	if got := strings.Join(vmStarts(pw), ","); got != "f1" {
		t.Errorf("vm-start sent to %q, want f1 only", got)
	}
}

// TestOnHostFailsWhenTheHostNeverAnswers: the packet went out but the guest
// could not be started; the error says so and names the follow-up.
func TestOnHostFailsWhenTheHostNeverAnswers(t *testing.T) {
	eng, _ := vmTestEngine(t)

	err := eng.OnHost(context.Background(), &bytes.Buffer{}, "f0")
	if err == nil || !strings.Contains(err.Error(), "not started") ||
		!strings.Contains(err.Error(), "f3sctl power vms on") {
		t.Fatalf("OnHost err = %v, want the unstarted guest and the follow-up named", err)
	}
}

// TestUntilHostsUpRetriesAFailedStart: the first vm-start can race the
// host's own boot, so a failure is retried rather than final.
func TestUntilHostsUpRetriesAFailedStart(t *testing.T) {
	eng, pw := vmTestEngine(t, "f0")
	h, _ := eng.cfg.Inventory.ByName("f0")
	var tries int
	act := func(ctx context.Context, log io.Writer, h inventory.Host) error {
		tries++
		if tries < 3 {
			return errors.New("vmm not loaded yet")
		}
		return eng.startVM(ctx, log, h)
	}

	var log bytes.Buffer
	if pending := eng.untilHostsUp(context.Background(), &log, []inventory.Host{h}, act, nil); pending != nil {
		t.Fatalf("pending = %v, want f0 done after retries", pending)
	}
	if tries != 3 || len(vmStarts(pw)) != 1 {
		t.Errorf("tries = %d, vm-starts = %v; want two failures then one start", tries, vmStarts(pw))
	}
	if !strings.Contains(log.String(), "retrying") {
		t.Errorf("log does not show the retry:\n%s", log.String())
	}
}

// TestUntilHostsUpLogsARepeatedFailureOnce: a host failing the same way every
// round is logged once, not once per poll for the whole budget.
func TestUntilHostsUpLogsARepeatedFailureOnce(t *testing.T) {
	eng, _ := vmTestEngine(t, "f0")
	h, _ := eng.cfg.Inventory.ByName("f0")
	var tries int
	act := func(context.Context, io.Writer, inventory.Host) error {
		tries++
		if tries < 5 {
			return errors.New("doas: operation not permitted")
		}
		return nil
	}

	var log bytes.Buffer
	if pending := eng.untilHostsUp(context.Background(), &log, []inventory.Host{h}, act, nil); pending != nil {
		t.Fatalf("pending = %v, want f0 done", pending)
	}
	if n := strings.Count(log.String(), "retrying"); n != 1 {
		t.Errorf("logged %d retries for 4 identical failures, want 1:\n%s", n, log.String())
	}
}
