package power

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.buetow.org/f3sctl/internal/config"
	"git.buetow.org/f3sctl/internal/gogios"
	"git.buetow.org/f3sctl/internal/inventory"
	"git.buetow.org/f3sctl/internal/powertest"
)

// This file exercises off()'s and on()'s ordering and refusal logic purely
// against fake PowerBackend/FansBackend/NFSChecker/ZusbChecker
// implementations -- no ssh(1), no exec(2), no packet on the wire. Before
// backends.go these stages of a shutdown or a wake could only be driven with
// a non-empty host list by actually SSHing somewhere (see the "What is NOT
// seamed is e.ssh" comment on testEngine, above); wiring the seams this
// refactor adds is what closes that gap.
//
// off()'s tests still send the fan plug through powertest.FakeShelly (an
// httptest server), which predates this refactor and already exercises
// FansBackend's real adapter end to end for the one call off() makes;
// duplicating it behind a fake here would test less, not more. on()'s tests
// use fakeFans instead, because they need a second, failing call as well (see
// fakeFans' own doc).

// sequence records the order calls land in across more than one fake, so a
// test can assert that the zusb pre-flight runs to completion before any
// host is powered off, not merely that both happened.
type sequence struct {
	mu  sync.Mutex
	log []string
}

func (s *sequence) add(step string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, step)
}

func (s *sequence) get() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

// fakePower fakes PowerBackend: it records every call and lets a test script
// a failure for a named host without any SSH client existing at all.
type fakePower struct {
	mu sync.Mutex
	// seq, if set, gets a "poweroff:<host>" and "wake:<host>" entry for every
	// PowerOff/Wake call, so a test can compare it against a fakeZusb or
	// fakeFans sharing the same sequence.
	seq *sequence

	powerOffErr map[string]error
	// onPowerOff runs after a successful scripted PowerOff, before it
	// returns. Used to flip a host's fake liveness to "off" so
	// awaitPowerDown can confirm it went silent without a real ping.
	onPowerOff func(h inventory.Host)
	// onPowerOffStart and onPowerOffEnd bracket the call, whether or not it
	// was scripted to fail. They are what the parallel-shutdown tests observe
	// concurrency with: how many hosts are inside PowerOff at once is the
	// only externally visible difference between shutting a batch down
	// together and shutting it down one host at a time. Both run outside
	// f.mu, so a hook may call back into the fake.
	onPowerOffStart func(h inventory.Host)
	onPowerOffEnd   func(h inventory.Host)
	// wakeErr scripts a Wake failure for a named host, the same way
	// powerOffErr does for PowerOff -- used by on()'s abort tests to prove a
	// magic packet that fails mid-sequence stops the rest of the hosts from
	// being woken.
	wakeErr map[string]error

	// agentVerbErr scripts an AgentVerb failure for a named host. off()'s
	// CARP quiesce runs through AgentVerb, and a member that cannot be
	// quiesced is what sends the whole run down the sequential path -- so a
	// test needs to be able to fail exactly one host's verb.
	agentVerbErr map[string]error

	poweroffs  []string
	wakes      []string
	agentVerbs []string
}

func (f *fakePower) Wake(h inventory.Host) error {
	f.mu.Lock()
	f.wakes = append(f.wakes, h.Name)
	err := f.wakeErr[h.Name]
	f.mu.Unlock()

	if f.seq != nil {
		f.seq.add("wake:" + h.Name)
	}
	return err
}

// wakeCalls returns the hosts Wake was called for, in order.
func (f *fakePower) wakeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.wakes...)
}

func (f *fakePower) AgentVerb(_ context.Context, h inventory.Host, verb string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agentVerbs = append(f.agentVerbs, verb+":"+h.Name)
	return "", f.agentVerbErr[h.Name]
}

// verbCalls returns the "<verb>:<host>" pairs AgentVerb was called with.
//
// Sorted rather than in call order: the quiesce runs its hosts concurrently,
// so call order is genuinely undefined and asserting on it would produce a
// test that fails once a fortnight for no reason.
func (f *fakePower) verbCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.agentVerbs...)
	sort.Strings(out)
	return out
}

func (f *fakePower) PowerOff(_ context.Context, h inventory.Host) (out, diag string, err error) {
	if f.onPowerOffStart != nil {
		f.onPowerOffStart(h)
	}

	f.mu.Lock()
	f.poweroffs = append(f.poweroffs, h.Name)
	err = f.powerOffErr[h.Name]
	f.mu.Unlock()

	if f.seq != nil {
		f.seq.add("poweroff:" + h.Name)
	}
	if err == nil && f.onPowerOff != nil {
		f.onPowerOff(h)
	}
	if f.onPowerOffEnd != nil {
		f.onPowerOffEnd(h)
	}
	return "", "", err
}

func (f *fakePower) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.poweroffs...)
}

// fakeFans fakes FansBackend. Set can be scripted to fail once, the same
// shape as fakePower.powerOffErr, so on()'s abort test can prove a plug that
// refuses to switch on stops the wake sequence before a single magic packet
// goes out -- without a Shelly plug or an httptest server involved at all.
//
// off()'s tests reuse powertest.FakeShelly (an httptest server) instead,
// because that already exercises FansBackend's real HTTP adapter end to end
// for the one call off() makes; on()'s tests need a second, failing call as
// well, which a plain Go fake scripts far more directly than a second HTTP
// fixture would.
type fakeFans struct {
	mu  sync.Mutex
	seq *sequence

	setErr error

	state bool
	calls []bool // the requested state of every Set call, in order

	// onSet, if set, runs at the start of every Set, outside f.mu.
	onSet func(on bool)
}

func (f *fakeFans) Status(context.Context) (FansState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return FansState{On: f.state}, nil
}

func (f *fakeFans) Set(_ context.Context, on bool) (FansState, error) {
	if f.onSet != nil {
		f.onSet(on)
	}
	f.mu.Lock()
	f.calls = append(f.calls, on)
	err := f.setErr
	if err == nil {
		f.state = on
	}
	st := FansState{On: f.state}
	f.mu.Unlock()

	if f.seq != nil {
		f.seq.add("fans:" + strconv.FormatBool(on))
	}
	return st, err
}

// setCalls returns the state requested by each Set call, in order.
func (f *fakeFans) setCalls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.calls...)
}

// fakeZusb reports "absent" by default. Both verbs can fail per host.
type fakeZusb struct {
	mu  sync.Mutex
	seq *sequence

	status    map[string]string
	statusErr map[string]error
	unloadErr map[string]error

	statusCalls []string
	unloadCalls []string
}

func (z *fakeZusb) Status(_ context.Context, h inventory.Host) (string, error) {
	z.mu.Lock()
	z.statusCalls = append(z.statusCalls, h.Name)
	state, ok := z.status[h.Name]
	err := z.statusErr[h.Name]
	z.mu.Unlock()

	if z.seq != nil {
		z.seq.add("zusb-status:" + h.Name)
	}
	if !ok {
		state = "absent"
	}
	return state, err
}

func (z *fakeZusb) Unload(_ context.Context, h inventory.Host) (string, error) {
	z.mu.Lock()
	z.unloadCalls = append(z.unloadCalls, h.Name)
	err := z.unloadErr[h.Name]
	z.mu.Unlock()

	if z.seq != nil {
		z.seq.add("zusb-unload:" + h.Name)
	}
	return "", err
}

// fakeNFS fakes NFSChecker's Unmount half. Mounts is implemented only so
// fakeNFS satisfies the interface -- checkLocalNFS lists what is mounted
// through Engine.localMounts/nfsMounts, the pre-existing seam (see
// NFSChecker's doc in backends.go), not through here.
type fakeNFS struct {
	mu         sync.Mutex
	unmountErr map[string]error
	calls      []string
}

func (n *fakeNFS) Mounts(context.Context) ([]string, error) { return nil, nil }

func (n *fakeNFS) Unmount(_ context.Context, mountpoint string) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, mountpoint)
	if err, ok := n.unmountErr[mountpoint]; ok {
		return "device or resource busy", err
	}
	return "", nil
}

// TestOffRunsThroughFakeBackendsEndToEnd drives a full shutdown -- NFS
// pre-flight, zusb pre-flight, poweroff, confirmation, fans off -- with none
// of PowerBackend, ZusbChecker or the fan plug's mechanism real. This is the
// path testEngine's own doc says was previously unreachable without a real
// SSH client.
func TestOffRunsThroughFakeBackendsEndToEnd(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	eng := testEngine(t, shelly, "f1")
	eng.downProbeInterval = time.Millisecond

	f1IP := hostIP(t, eng, "f1")
	var mu sync.Mutex
	live := map[string]bool{f1IP: true}
	eng.isUp = func(_ context.Context, ip string) (bool, bool) {
		mu.Lock()
		defer mu.Unlock()
		return live[ip], true
	}

	zusb := &fakeZusb{}
	eng.zusb = zusb

	power := &fakePower{
		onPowerOff: func(h inventory.Host) {
			mu.Lock()
			live[h.IP] = false
			mu.Unlock()
		},
	}
	eng.power = power

	var log bytes.Buffer
	if err := eng.Off(context.Background(), &log); err != nil {
		t.Fatalf("power off: %v", err)
	}

	if got := power.calls(); len(got) != 1 || got[0] != "f1" {
		t.Errorf("PowerOff calls = %v, want exactly [f1]", got)
	}
	if got := zusb.statusCalls; len(got) != 1 || got[0] != "f1" {
		t.Errorf("zusb-status calls = %v, want exactly [f1]", got)
	}
	if len(zusb.unloadCalls) != 0 {
		t.Errorf("zusb-unload calls = %v, want none: nothing reported the pool loaded", zusb.unloadCalls)
	}
	if got := shelly.SetCalls(); len(got) != 1 || got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=false: the rack went idle", got)
	}
}

// TestOffExportsZusbBeforeAnyHostIsPoweredOff pins the pre-flight ordering
// off()'s own doc promises: zusb is exported everywhere it is held before
// the first poweroff is sent, not interleaved with it.
func TestOffExportsZusbBeforeAnyHostIsPoweredOff(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	eng := testEngine(t, shelly, "f0", "f1", "f3")
	eng.downProbeInterval = time.Millisecond

	var mu sync.Mutex
	live := map[string]bool{}
	for _, name := range []string{"f0", "f1", "f3"} {
		live[hostIP(t, eng, name)] = true
	}
	eng.isUp = func(_ context.Context, ip string) (bool, bool) {
		mu.Lock()
		defer mu.Unlock()
		return live[ip], true
	}

	seq := &sequence{}
	zusb := &fakeZusb{seq: seq, status: map[string]string{"f1": "loaded"}}
	eng.zusb = zusb
	power := &fakePower{
		seq: seq,
		onPowerOff: func(h inventory.Host) {
			mu.Lock()
			live[h.IP] = false
			mu.Unlock()
		},
	}
	eng.power = power

	var log bytes.Buffer
	if err := eng.Off(context.Background(), &log); err != nil {
		t.Fatalf("power off: %v", err)
	}

	if got := zusb.unloadCalls; len(got) != 1 || got[0] != "f1" {
		t.Fatalf("zusb-unload calls = %v, want exactly [f1]: only f1 reported the pool loaded", got)
	}

	got := seq.get()
	firstPoweroff := len(got)
	for i, step := range got {
		if strings.HasPrefix(step, "poweroff:") {
			firstPoweroff = i
			break
		}
	}
	for i, step := range got {
		if i >= firstPoweroff {
			break
		}
		if strings.HasPrefix(step, "poweroff:") {
			t.Fatalf("sequence = %v, want no poweroff before the zusb pre-flight finished", got)
		}
	}
	for _, step := range got[firstPoweroff:] {
		if strings.HasPrefix(step, "zusb-") {
			t.Fatalf("sequence = %v, want no zusb call after the first poweroff", got)
		}
	}
}

func TestOffAbortsWhenNFSInspectionFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
	}{
		{"initial listing", 1},
		{"recheck after failed unmount", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, true)
			eng := testEngine(t, shelly, "f0")
			power := &fakePower{onPowerOff: trackedLiveness(t, eng, "f0")}
			eng.power = power
			eng.zusb = &fakeZusb{}
			eng.nfs = &fakeNFS{unmountErr: map[string]error{"/mnt/nfs": errors.New("busy")}}
			listErr := errors.New("mount: inspection failed")
			calls := 0
			eng.nfsMounts = func(context.Context) ([]string, error) {
				calls++
				if calls == tc.failAt {
					return nil, listErr
				}
				return []string{"/mnt/nfs"}, nil
			}

			var log bytes.Buffer
			if err := eng.Off(context.Background(), &log); !errors.Is(err, listErr) {
				t.Errorf("power off = %v, want inspection failure %v", err, listErr)
			}
			if got := power.calls(); len(got) != 0 {
				t.Errorf("PowerOff calls = %v, want none", got)
			}
			if got := shelly.SetCalls(); len(got) != 0 {
				t.Errorf("Switch.Set calls = %v, want none", got)
			}
		})
	}
}

// TestOffAbortsWhenNFSWontUnmount is the negative test for the cheapest
// possible place to stop: a local NFS mount that will not let go must abort
// the whole shutdown before the zusb pre-flight or any host is touched.
func TestOffAbortsWhenNFSWontUnmount(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	eng := testEngine(t, shelly, "f0")
	eng.nfsMounts = func(context.Context) ([]string, error) {
		return []string{"/mnt/nfs"}, nil
	}
	eng.nfs = &fakeNFS{unmountErr: map[string]error{"/mnt/nfs": errors.New("device is busy")}}

	zusb := &fakeZusb{}
	eng.zusb = zusb
	power := &fakePower{}
	eng.power = power

	var log bytes.Buffer
	err := eng.Off(context.Background(), &log)
	if err == nil {
		t.Fatal("power off succeeded, want the stuck NFS mount to abort it")
	}
	if !strings.Contains(err.Error(), "/mnt/nfs") {
		t.Errorf("error = %v, want it to name the stuck mount", err)
	}
	if len(zusb.statusCalls) != 0 {
		t.Errorf("zusb pre-flight ran = %v, want none: the run must abort before it", zusb.statusCalls)
	}
	if got := power.calls(); len(got) != 0 {
		t.Errorf("PowerOff calls = %v, want none: the rack was never reached", got)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none: the rack was never reached", got)
	}
}

func TestOffAbortsWhenZusbStatusIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		err         error
	}{
		{"inspection failed", "absent", errors.New("zpool list failed")},
		{"unknown", "unloaded", nil},
		{"empty", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := testEngine(t, powertest.NewFakeShelly(t, true), "f0", "f1")
			eng.downProbeInterval = time.Millisecond
			power := &fakePower{onPowerOff: trackedLiveness(t, eng, "f0", "f1")}
			eng.power = power
			zusb := &fakeZusb{
				status:    map[string]string{"f0": tc.state},
				statusErr: map[string]error{"f0": tc.err},
			}
			eng.zusb = zusb

			err := eng.Off(context.Background(), &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "f0") || !strings.Contains(err.Error(), "zusb") {
				t.Errorf("Off error = %v, want zusb failure on f0", err)
			}
			if got := power.calls(); len(got) != 0 || len(zusb.unloadCalls) != 0 {
				t.Errorf("poweroff = %v, unload = %v, want neither", got, zusb.unloadCalls)
			}
		})
	}
}

// TestOffAbortsWhenZusbExportFails is the negative test for the second
// pre-flight stage: a pool that will not export must abort before any
// poweroff is sent, so the rack is never touched with the pool still held by
// a host about to lose USB power mid-write.
func TestOffAbortsWhenZusbExportFails(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	eng := testEngine(t, shelly, "f0")
	eng.zusb = &fakeZusb{
		status:    map[string]string{"f0": "loaded"},
		unloadErr: map[string]error{"f0": errors.New("zusb-unload: zpool export failed")},
	}
	power := &fakePower{}
	eng.power = power

	var log bytes.Buffer
	err := eng.Off(context.Background(), &log)
	if err == nil {
		t.Fatal("power off succeeded, want the failed zusb export to abort it")
	}
	if !strings.Contains(err.Error(), "f0") {
		t.Errorf("error = %v, want it to name the host", err)
	}
	if got := power.calls(); len(got) != 0 {
		t.Errorf("PowerOff calls = %v, want none: aborted before any poweroff", got)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none: the rack was never touched", got)
	}
}

// TestOffReportsPowerOffFailureAndLeavesFansOn is the negative test for the
// last mechanism stage: a host that refuses the poweroff itself must fail the
// run and, just as importantly, must never reach the fans-off step.
func TestOffReportsPowerOffFailureAndLeavesFansOn(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	eng := testEngine(t, shelly, "f0")
	eng.zusb = &fakeZusb{}
	eng.power = &fakePower{
		powerOffErr: map[string]error{"f0": errors.New("ssh: connect to host 10.20.0.130 port 22: Operation timed out")},
	}

	var log bytes.Buffer
	err := eng.Off(context.Background(), &log)
	if err == nil {
		t.Fatal("power off succeeded, want the PowerOff failure on f0 to fail the run")
	}
	if !strings.Contains(err.Error(), "f0") {
		t.Errorf("error = %v, want it to name f0", err)
	}
	if !strings.Contains(err.Error(), fansLeftOn) {
		t.Errorf("error = %v, want it to say %q", err, fansLeftOn)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Fatalf("Switch.Set calls = %v, want none: a failed shutdown must not touch the fans", got)
	}
}

// TestOffFailsWhenAnAcceptedHostNeverGoesSilent is the negative test for the
// confirm step (confirmPowerDown): a host that accepts the poweroff but keeps
// answering -- the 2026-08-08 wedge -- must fail the run exactly like a host
// that refused, and must keep the fans on.
func TestOffFailsWhenAnAcceptedHostNeverGoesSilent(t *testing.T) {
	rig := newOffTestRig(t, "f0")
	rig.power.onPowerOff = func(inventory.Host) {} // accepted, but stays up
	rig.eng.powerDownTimeout = 20 * time.Millisecond
	fans := &fakeFans{state: true}
	rig.eng.fans = fans

	err := rig.eng.Off(context.Background(), &rig.log)
	if err == nil {
		t.Fatal("power off succeeded, want the unconfirmed f0 to fail the run")
	}
	if !strings.Contains(err.Error(), "f0") || !strings.Contains(err.Error(), fansLeftOn) {
		t.Errorf("error = %v, want it to name f0 and say %q", err, fansLeftOn)
	}
	if got := rig.power.calls(); len(got) != 1 || got[0] != "f0" {
		t.Errorf("PowerOff calls = %v, want exactly [f0]", got)
	}
	if !strings.Contains(rig.log.String(), "confirm power-down") {
		t.Errorf("the timing summary does not mention the confirm step:\n%s", rig.log.String())
	}
	if len(fans.calls) != 0 {
		t.Fatalf("fan Set calls = %v, want none: an unconfirmed shutdown must not touch the fans", fans.calls)
	}
}

// TestOnRunsThroughFakeBackendsEndToEnd drives a full wake -- fans on, then a
// magic packet to every PowerGroup host -- with neither the fan plug nor
// PowerBackend's Wake mechanism real. This is on()'s half of the gap
// TestOffRunsThroughFakeBackendsEndToEnd closes for off(): before backends.go
// this ordering could only be observed against a real Shelly plug and real
// NICs on the wire.
func TestOnRunsThroughFakeBackendsEndToEnd(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngine(t, shelly)
	eng.probe = newSSHAnswers(hostNames(eng.cfg.Inventory.PowerGroup())...)

	seq := &sequence{}
	fans := &fakeFans{seq: seq}
	eng.fans = fans
	power := &fakePower{seq: seq}
	eng.power = power

	var log bytes.Buffer
	if err := eng.On(context.Background(), &log); err != nil {
		t.Fatalf("power on: %v", err)
	}

	if got := fans.setCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("fans Set calls = %v, want exactly one with on=true", got)
	}
	if got := power.wakeCalls(); len(got) != 3 || got[0] != "f0" || got[1] != "f1" || got[2] != "f3" {
		t.Fatalf("Wake calls = %v, want exactly [f0 f1 f3], PowerGroup order", got)
	}

	// The fans must be switched on before the first magic packet goes out --
	// On's own doc says waking hosts with no cooling running is worse than
	// leaving them off.
	got := seq.get()
	if len(got) == 0 || got[0] != "fans:true" {
		t.Fatalf("sequence = %v, want it to start with fans:true", got)
	}
	for _, step := range got {
		if strings.HasPrefix(step, "wake:") {
			break
		}
		if step == "fans:true" {
			continue
		}
		t.Fatalf("sequence = %v, want nothing but fans:true before the first wake", got)
	}
}

// TestOnAbortsWhenFansWontSwitchOn is the negative test for on()'s first
// stage: a plug that refuses to switch on must stop the whole wake before a
// single magic packet is sent, the same way a stuck NFS mount stops off()
// before the zusb pre-flight.
func TestOnAbortsWhenFansWontSwitchOn(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngine(t, shelly)

	eng.fans = &fakeFans{setErr: errors.New("shelly plug did not change state")}
	power := &fakePower{}
	eng.power = power

	var log bytes.Buffer
	err := eng.On(context.Background(), &log)
	if err == nil {
		t.Fatal("power on succeeded, want the failed fan switch to abort it")
	}
	if !strings.Contains(err.Error(), "fans off") {
		t.Errorf("error = %v, want it to say why: refusing to wake hosts with the fans off", err)
	}
	if got := power.wakeCalls(); len(got) != 0 {
		t.Errorf("Wake calls = %v, want none: no host is woken with no cooling running", got)
	}
}

// TestOnAbortsWhenWakeFails is the negative test for on()'s second stage: a
// host that refuses its magic packet must stop the sequence before any host
// after it in the list is woken, and must surface the failure rather than
// carry on quietly.
func TestOnAbortsWhenWakeFails(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngine(t, shelly)

	eng.fans = &fakeFans{}
	power := &fakePower{
		wakeErr: map[string]error{"f1": errors.New("sending magic packet to f1: network is unreachable")},
	}
	eng.power = power

	var log bytes.Buffer
	err := eng.On(context.Background(), &log)
	if err == nil {
		t.Fatal("power on succeeded, want the failed Wake on f1 to abort it")
	}
	if !strings.Contains(err.Error(), "f1") {
		t.Errorf("error = %v, want it to name f1", err)
	}
	if got := power.wakeCalls(); len(got) != 2 || got[0] != "f0" || got[1] != "f1" {
		t.Fatalf("Wake calls = %v, want exactly [f0 f1]: f3 must never be reached "+
			"once f1's magic packet failed", got)
	}
}

// TestRewakeResendsToEveryHostAndLogsFailures pins Engine.rewake: every host of
// the wake gets another magic packet, and one host's send error is logged
// without stopping the packets to the hosts after it.
func TestRewakeResendsToEveryHostAndLogsFailures(t *testing.T) {
	power := &fakePower{wakeErr: map[string]error{"f1": errors.New("network is unreachable")}}
	eng := &Engine{power: power}
	hosts := []inventory.Host{{Name: "f0"}, {Name: "f1"}, {Name: "f3"}, {Name: "f2"}}

	var log bytes.Buffer
	eng.rewake(&log, hosts)

	if got := power.wakeCalls(); strings.Join(got, ",") != "f0,f1,f3,f2" {
		t.Errorf("Wake calls = %v, want every host re-woken, f1's failure notwithstanding", got)
	}
	if !strings.Contains(log.String(), "re-sending the magic packet to f1") {
		t.Errorf("log = %q, want f1's failed re-send reported", log.String())
	}
}

// TestOnFailsAndUnmutesWhenANodeNeverComesBack pins on()'s timeout path: the
// wake returns an error naming the missing node rather than claiming success.
// That Gogios is still un-muted, so the node alerts, is the monitor's half
// (gogios.Monitor.UnmuteGogios, pinned in internal/gogios); here the monitor
// reports the timeout and on() must word it as an incomplete wake.
func TestOnFailsAndUnmutesWhenANodeNeverComesBack(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngineFullInventory(t, shelly)
	eng.fans = &fakeFans{}
	eng.power = &fakePower{}
	mon := &fakeMonitor{unmuteGogios: func(context.Context, io.Writer, func()) error {
		return clusterNeverAnswered("r0")
	}}
	eng.monitor = mon

	var log bytes.Buffer
	err := eng.On(context.Background(), &log)
	if !errors.Is(err, gogios.ErrClusterIncomplete) || !strings.Contains(err.Error(), "wake incomplete") ||
		!strings.HasSuffix(err.Error(), ": r0") {
		t.Fatalf("On err = %v, want an incomplete wake naming r0", err)
	}
	if got := mon.callsList(); len(got) != 1 || got[0] != "unmute-gogios" {
		t.Errorf("monitor calls = %v, want the wake's one wait-then-un-mute", got)
	}
	if strings.Contains(log.String(), "All k3s nodes answer") {
		t.Errorf("log = %q, must not claim the cluster answered", log.String())
	}
}

// TestOnInterruptedWhileWaitingForTheCluster pins a Ctrl-C during the wake's
// cluster wait: the error must say the wake was interrupted and Gogios left
// muted -- not "woke, but Gogios is not fully un-muted".
func TestOnInterruptedWhileWaitingForTheCluster(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngineFullInventory(t, shelly)
	eng.fans = &fakeFans{}
	eng.power = &fakePower{}
	mon := &fakeMonitor{unmuteGogios: abandonOnCancel}
	eng.monitor = mon
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)

	err := eng.On(ctx, &bytes.Buffer{})
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "woke") {
		t.Fatalf("On err = %v, want a wrapped context.Canceled that does not claim a wake", err)
	}
	if !errors.Is(err, gogios.ErrWaitAbandoned) || !strings.Contains(err.Error(), "before every k3s node answered") {
		t.Errorf("On err = %v, want the abandoned-wait wording", err)
	}
	if !strings.Contains(err.Error(), "f3sctl monitoring unmute") {
		t.Errorf("On err = %v, want it to name `f3sctl monitoring unmute`", err)
	}
	if got := mon.callsList(); len(got) != 1 || got[0] != "unmute-gogios" {
		t.Errorf("monitor calls = %v, want no un-mute beyond the abandoned wait", got)
	}
}

// TestOnInterruptedWhileUnmuting covers a cancel that lands during the
// un-mute itself, after the cluster wait ended: the wait was not abandoned,
// so "before every k3s node answered" would be false. The error must say the
// un-mute was interrupted and how to check, and keep ErrClusterIncomplete in
// the chain when the wait had timed out with a node missing.
//
// The gateway error is the one gogios.Monitor's SSH path returns: it names
// the gateway but does not wrap the cancel, so on() must add it.
func TestOnInterruptedWhileUnmuting(t *testing.T) {
	gatewayErr := errors.New("could not gogios-unmute Gogios on: [blowfish]")
	cases := []struct {
		name       string
		err        error
		incomplete bool
	}{
		{"every node up", gatewayErr, false},
		{"after the wait timed out", fmt.Errorf("%w; %w", clusterNeverAnswered("r0"), gatewayErr), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, false)
			eng := testEngineFullInventory(t, shelly)
			eng.fans = &fakeFans{}
			eng.power = &fakePower{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			eng.monitor = &fakeMonitor{unmuteGogios: func(context.Context, io.Writer, func()) error {
				cancel() // Ctrl-C mid un-mute
				return tc.err
			}}

			err := eng.On(ctx, &bytes.Buffer{})
			if !errors.Is(err, context.Canceled) || errors.Is(err, gogios.ErrWaitAbandoned) {
				t.Fatalf("On err = %v, want context.Canceled and not an abandoned wait", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "while un-muting Gogios") || !strings.Contains(msg, "f3sctl monitoring status") ||
				strings.Contains(msg, "before every k3s node answered") {
				t.Errorf("On err = %v, want the interrupted-un-mute wording", err)
			}
			if got := errors.Is(err, gogios.ErrClusterIncomplete); got != tc.incomplete {
				t.Errorf("errors.Is(err, ErrClusterIncomplete) = %v, want %v: %v", got, tc.incomplete, err)
			}
		})
	}
}

// TestOnInterruptedBeforeTheFansIsNotARefusal: a cancel that stops the fan
// plug's request is an interruption, not "refusing to wake with the fans off".
func TestOnInterruptedBeforeTheFansIsNotARefusal(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngine(t, shelly)
	power := &fakePower{}
	eng.power = power
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := eng.On(ctx, &bytes.Buffer{})
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "refusing") {
		t.Fatalf("On err = %v, want a wrapped context.Canceled, not a refusal", err)
	}
	if !strings.Contains(err.Error(), "f3sctl power on") {
		t.Errorf("On err = %v, want it to name the command to re-run", err)
	}
	if got := power.wakeCalls(); len(got) != 0 {
		t.Errorf("Wake calls = %v, want none", got)
	}
}

// TestOnResendsMagicPacketsWhileTheClusterIsDown pins the rewake wiring in
// on(): the rewake the monitor calls while a node stays down re-sends the
// woken hosts their packets, so Wake is called more than once per host before
// the cluster answers. How often the monitor calls it is its own concern
// (pinned in internal/gogios).
func TestOnResendsMagicPacketsWhileTheClusterIsDown(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngineFullInventory(t, shelly)
	eng.fans = &fakeFans{}
	power := &fakePower{}
	eng.power = power
	eng.monitor = &fakeMonitor{unmuteGogios: func(_ context.Context, _ io.Writer, rewake func()) error {
		rewake()
		rewake()
		return nil
	}}

	if err := eng.On(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatalf("On: %v", err)
	}
	hosts := len(eng.cfg.Inventory.PowerGroup())
	if got := len(power.wakeCalls()); got != 3*hosts {
		t.Errorf("Wake calls = %d for %d hosts, want each host's packet sent once and re-sent twice", got, hosts)
	}
}

// TestOnReportsAGatewayFailureAfterACompleteWake pins the other error: every
// node came back but one gateway could not be un-muted. That is not an
// incomplete wake, and the error says so.
func TestOnReportsAGatewayFailureAfterACompleteWake(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	eng := testEngineFullInventory(t, shelly)
	eng.fans = &fakeFans{}
	eng.power = &fakePower{}
	eng.monitor = &fakeMonitor{unmuteGogios: func(context.Context, io.Writer, func()) error {
		return errors.New("could not gogios-unmute Gogios on: [blowfish]")
	}}

	err := eng.On(context.Background(), &bytes.Buffer{})
	if err == nil || errors.Is(err, gogios.ErrClusterIncomplete) || !strings.Contains(err.Error(), "woke, but") {
		t.Fatalf("On err = %v, want a complete wake with a failed un-mute", err)
	}
}

// TestNFSBackendMountsUsesTheSameSeamAsCheckLocalNFS is the regression test
// for oz0: execNFS.Mounts used to call the free function localNFSMounts
// directly instead of going through Engine.localMounts/nfsMounts, the seam
// checkLocalNFS itself is built on. A test that stubbed nfsMounts but not nfs
// would then have nfsBackend().Mounts() silently read the real mount table of
// whatever machine ran the test instead of the fake. Nothing in production
// calls nfsBackend().Mounts() today (see NFSChecker's doc in backends.go), so
// this is the only thing that would have caught the drift.
func TestNFSBackendMountsUsesTheSameSeamAsCheckLocalNFS(t *testing.T) {
	e := &Engine{
		nfsMounts: func(context.Context) ([]string, error) {
			return []string{"/fake/mount"}, nil
		},
	}

	got, err := e.nfsBackend().Mounts(context.Background())
	if err != nil {
		t.Fatalf("nfsBackend().Mounts: %v", err)
	}
	if len(got) != 1 || got[0] != "/fake/mount" {
		t.Fatalf("Mounts = %v, want [/fake/mount] from the stubbed nfsMounts field, "+
			"not whatever is really mounted on the test box", got)
	}
}

// trackedLiveness wires eng.isUp to a map seeded true for upHosts, and
// returns the onPowerOff callback fakePower needs to flip a host silent once
// its scripted PowerOff succeeds -- the mechanism awaitPowerDown depends on to
// confirm a shutdown actually completed, without a real ping. Driving
// Off/OffAll all the way through awaitPowerDown needs this exact wiring;
// TestOffRunsThroughFakeBackendsEndToEnd and
// TestOffExportsZusbBeforeAnyHostIsPoweredOff still inline their own copy of
// it rather than calling this -- worth consolidating onto this helper next
// time either of them is touched, but not redone here to keep this change
// small.
func trackedLiveness(t *testing.T, eng *Engine, upHosts ...string) func(inventory.Host) {
	t.Helper()
	var mu sync.Mutex
	live := map[string]bool{}
	for _, name := range upHosts {
		live[hostIP(t, eng, name)] = true
	}
	eng.isUp = func(_ context.Context, ip string) (bool, bool) {
		mu.Lock()
		defer mu.Unlock()
		return live[ip], true
	}
	return func(h inventory.Host) {
		mu.Lock()
		live[h.IP] = false
		mu.Unlock()
	}
}

// TestOffProceedsWhenNFSWasAlreadyUnmountedByTheRace is pz0's test:
// checkLocalNFS's post-failure re-check ("it may have gone away between
// listing and unmounting") must let the run continue when a second listing no
// longer shows the mountpoint, rather than treat the failed Unmount as fatal.
//
// nfsMounts is scripted to answer differently on its two calls: the initial
// listing (which finds the mount and drives the Unmount attempt) and the
// re-check after Unmount fails (which finds it already gone) both go through
// this same field, per Engine.localMounts' doc -- so the race and its
// resolution are both driven through the one seam checkLocalNFS actually
// uses, not two independent fakes that could disagree.
func TestOffProceedsWhenNFSWasAlreadyUnmountedByTheRace(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	eng := testEngine(t, shelly, "f0")

	var listCalls int
	eng.nfsMounts = func(context.Context) ([]string, error) {
		listCalls++
		if listCalls == 1 {
			return []string{"/mnt/nfs"}, nil
		}
		// The re-check: something else unmounted it in the meantime.
		return nil, nil
	}
	eng.nfs = &fakeNFS{unmountErr: map[string]error{"/mnt/nfs": errors.New("device is busy")}}

	zusb := &fakeZusb{}
	eng.zusb = zusb
	power := &fakePower{onPowerOff: trackedLiveness(t, eng, "f0")}
	eng.power = power

	var log bytes.Buffer
	if err := eng.Off(context.Background(), &log); err != nil {
		t.Fatalf("power off: %v", err)
	}

	if listCalls != 2 {
		t.Fatalf("nfsMounts called %d times, want 2: the initial listing and the post-failure re-check", listCalls)
	}
	if !strings.Contains(log.String(), "already unmounted") {
		t.Errorf("log = %q, want it to say /mnt/nfs was already unmounted", log.String())
	}
	if got := zusb.statusCalls; len(got) != 1 || got[0] != "f0" {
		t.Errorf("zusb-status calls = %v, want exactly [f0]: the run must proceed past the NFS check", got)
	}
	if got := power.calls(); len(got) != 1 || got[0] != "f0" {
		t.Errorf("PowerOff calls = %v, want exactly [f0]: the run must proceed to power off", got)
	}
}

// TestNewShellyClientFollowsTheHTTPSConfig pins the wiring from config to the
// infra client: plain HTTP unless shelly_https is set; with it set, the TLS
// resolver reads shelly_ca_file lazily and a missing CA is an error, never
// an unverified connection.
func TestNewShellyClientFollowsTheHTTPSConfig(t *testing.T) {
	cfg := config.Default()
	if c := newShellyClient("10.30.0.28", cfg); c.TLS != nil || c.HTTPFallback {
		t.Fatalf("default config gave TLS=%v fallback=%t, want plain HTTP", c.TLS != nil, c.HTTPFallback)
	}

	cfg.ShellyHTTPS = true
	cfg.ShellyHTTPFallback = true
	cfg.ShellyCAFile = []string{t.TempDir() + "/missing.pem"}
	c := newShellyClient("10.30.0.28", cfg)
	if c.TLS == nil || !c.HTTPFallback {
		t.Fatalf("shelly_https config gave TLS=%v fallback=%t, want both set", c.TLS != nil, c.HTTPFallback)
	}
	if _, err := c.TLS(); err == nil || !strings.Contains(err.Error(), "Shelly CA") {
		t.Errorf("TLS() with no CA file = %v, want a Shelly CA error", err)
	}
}
