package power

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"git.buetow.org/f3sctl/internal/inventory"
)

// fakeAC fakes ACBackend, recording each Set into a shared sequence so a test
// can check where the plug was switched relative to the poweroffs and wakes.
// setErr scripts a failure for one requested state; switchErr scripts the
// nastier one where the relay DID switch and the call still failed (a
// read-back cut short). onSet runs at the start of every Set, outside a.mu.
//
// Like the real execAC -- whose HTTP request fails on a done context -- Set
// switches nothing and returns ctx.Err() when its context is already done.
// That is what makes the cycle tests below notice a cut or restore that is
// not run on a detached context.
type fakeAC struct {
	mu        sync.Mutex
	seq       *sequence
	state     bool
	setErr    map[bool]error
	switchErr map[bool]error
	statusErr error
	onSet     func(on bool)
}

func (a *fakeAC) Status(context.Context) (ACState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return ACState{On: a.state}, a.statusErr
}

func (a *fakeAC) Set(ctx context.Context, on bool) (ACState, error) {
	if a.onSet != nil {
		a.onSet(on)
	}
	a.mu.Lock()
	if err := ctx.Err(); err != nil {
		st := ACState{On: a.state}
		a.mu.Unlock()
		return st, err // the request never left: nothing switched, nothing recorded
	}
	err := a.setErr[on]
	if err == nil {
		a.state = on
		err = a.switchErr[on]
	}
	st := ACState{On: a.state}
	a.mu.Unlock()

	a.seq.add("ac:" + strconv.FormatBool(on))
	return st, err
}

// cycleRig is newOffTestRig plus a fake AC plug and fake fans sharing one
// sequence with the fake power backend, and the cycle's waits collapsed.
type cycleRig struct {
	*offTestRig
	seq *sequence
	ac  *fakeAC
}

func newCycleRig(t *testing.T, up ...string) *cycleRig {
	t.Helper()
	rig := newOffTestRig(t, up...)
	rig.eng.cfg.Inventory.Hosts = inventory.Default().Hosts
	rig.eng.monitor = &fakeMonitor{}
	seq := &sequence{}
	rig.power.seq = seq
	ac := &fakeAC{seq: seq, state: true}
	rig.eng.ac = ac
	rig.eng.fans = &fakeFans{seq: seq, state: true}
	rig.eng.acOffDwell = time.Millisecond
	rig.eng.acSettleWait = time.Millisecond
	return &cycleRig{offTestRig: rig, seq: seq, ac: ac}
}

// indexOf returns where step first appears in steps, or -1.
func indexOf(steps []string, step string) int {
	for i, s := range steps {
		if s == step {
			return i
		}
	}
	return -1
}

// TestCycleAllOrdersOffACOffACOnThenWake pins the whole point of the cycle:
// every host is powered off before AC is cut, AC comes back before any magic
// packet goes out, and every f-host -- f2 included -- is woken afterwards.
func TestCycleAllOrdersOffACOffACOnThenWake(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f2", "f3")

	if err := rig.eng.CycleAll(context.Background(), &rig.log); err != nil {
		t.Fatalf("power all cycle: %v\n%s", err, rig.log.String())
	}

	steps := rig.seq.get()
	acOff, acOn := indexOf(steps, "ac:false"), indexOf(steps, "ac:true")
	if acOff < 0 || acOn < acOff {
		t.Fatalf("sequence = %v, want ac:false then ac:true", steps)
	}
	if got := rig.power.calls(); len(got) != 4 || got[3] != defaultStorageMaster {
		t.Errorf("poweroffs = %v, want all four hosts with the storage master last", got)
	}
	for _, h := range []string{"f0", "f1", "f2", "f3"} {
		if i := indexOf(steps, "poweroff:"+h); i < 0 || i > acOff {
			t.Errorf("poweroff:%s at %d, want it before AC is cut (at %d): %v", h, i, acOff, steps)
		}
		if i := indexOf(steps, "wake:"+h); i < acOn {
			t.Errorf("wake:%s at %d, want it after AC is restored (at %d): %v", h, i, acOn, steps)
		}
	}
	if !rig.ac.state {
		t.Error("AC plug left off at the end of a successful cycle")
	}
}

func TestCycleAllKeepsNFSWhenGuestStopFails(t *testing.T) {
	for _, mode := range []string{"parallel", "sequential"} {
		t.Run(mode, func(t *testing.T) {
			rig := newCycleRig(t, "f0", "f1", "f2", "f3")
			if mode == "sequential" {
				rig.power.agentVerbErr = map[string]error{"f1": errors.New("devd would not stop")}
			}
			rig.power.powerOffErr = map[string]error{"f3": errors.New("guests still running")}
			progress := &recordingReporter{}
			rig.eng.WithReporter(progress)

			err := rig.eng.CycleAll(context.Background(), &rig.log)
			if err == nil || !strings.Contains(err.Error(), "f3") || !strings.Contains(err.Error(), "f0") {
				t.Fatalf("err = %v, want failed f3 and skipped f0", err)
			}
			steps := rig.seq.get()
			for _, step := range []string{"poweroff:f0", "ac:false", "fans:false"} {
				if indexOf(steps, step) >= 0 {
					t.Errorf("unsafe %s after guest stop failed on f3: %v", step, steps)
				}
			}
			for _, host := range []string{"f1", "f2"} {
				if got := progress.hostState(host); !strings.HasPrefix(got, string(HostDone)) {
					t.Errorf("%s state = %q, want confirmed power-down", host, got)
				}
			}
			state := progress.hostState("f0")
			for _, want := range []string{"skipped", "NFS", "f3", "devd", "cron"} {
				if !strings.Contains(state, want) || !strings.Contains(rig.log.String(), want) {
					t.Fatalf("want %q in f0 state %q and log:\n%s", want, state, rig.log.String())
				}
			}
		})
	}
}

// TestCycleAllLeavesACAloneWhenTheShutdownFails pins the safety half: a host
// that did not complete its shutdown may still be running, so the run must
// stop before the plug is touched -- that is what distinguishes a cycle from
// `ac off --force` -- and must not wake anything either.
func TestCycleAllLeavesACAloneWhenTheShutdownFails(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f2", "f3")
	rig.power.powerOffErr = map[string]error{"f3": errors.New("ssh: connection refused")}

	err := rig.eng.CycleAll(context.Background(), &rig.log)
	if err == nil || !strings.Contains(err.Error(), "before touching AC") {
		t.Fatalf("err = %v, want the cycle to stop before touching AC", err)
	}
	for _, s := range rig.seq.get() {
		if strings.HasPrefix(s, "ac:") || strings.HasPrefix(s, "wake:") {
			t.Errorf("sequence has %q after a failed shutdown: %v", s, rig.seq.get())
		}
	}
}

// TestCycleAllRefusesToCutACUnderAHostStillAnswering covers the strict dark
// check: a host the shutdown believed gone but which still answers (here one
// whose poweroff "succeeded" without it ever going silent is simulated by
// keeping f2 live after the off) keeps AC on.
func TestCycleAllRefusesToCutACUnderAHostStillAnswering(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f3")
	f2 := hostIP(t, rig.eng, "f2")
	base := rig.eng.isUp
	rig.eng.isUp = func(ctx context.Context, ip string) (bool, bool) {
		if ip == f2 {
			// Silent to the single-ping skip in the shutdown pre-flight,
			// then back: the stricter AC check must still catch it.
			return rig.power.calls() != nil, true
		}
		return base(ctx, ip)
	}

	err := rig.eng.CycleAll(context.Background(), &rig.log)
	if err == nil || !strings.Contains(err.Error(), "refusing to cut f-host AC") {
		t.Fatalf("err = %v, want the AC cut refused", err)
	}
	if i := indexOf(rig.seq.get(), "ac:false"); i >= 0 {
		t.Errorf("AC was cut with f2 still answering: %v", rig.seq.get())
	}
}

// The relay may have switched before the restore's read-back failed.
// Report only what the plug can confirm and never proceed to the wake.
func TestCycleAllReportsAnACRestoreFailureLoudly(t *testing.T) {
	cases := []struct {
		name      string
		switched  bool
		statusErr error
		want      string
	}{
		{"restore refused", false, nil, "AC is still OFF"},
		{"read-back failed", true, nil, "AC is reported ON"},
		{"status unavailable", true, errors.New("no route to host"), "AC is unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newCycleRig(t, "f0", "f1", "f2", "f3")
			restoreErr := errors.New(tc.name)
			if tc.switched {
				rig.ac.switchErr = map[bool]error{true: restoreErr}
			} else {
				rig.ac.setErr = map[bool]error{true: restoreErr}
			}
			rig.ac.statusErr = tc.statusErr

			err := rig.eng.CycleAll(t.Context(), &rig.log)
			if !errors.Is(err, restoreErr) {
				t.Fatalf("err = %v, want wrapped restore error", err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "f3sctl ac on") {
				t.Errorf("err = %v, want %q and `f3sctl ac on`", err, tc.want)
			}
			if tc.switched && strings.Contains(err.Error(), "still OFF") {
				t.Errorf("err = %v, claims AC is still off after the relay switched on", err)
			}
			for _, s := range rig.seq.get() {
				if strings.HasPrefix(s, "wake:") {
					t.Errorf("woke a host after a failed restore: %v", rig.seq.get())
				}
			}
		})
	}
}

// TestCycleAllRestoresACEvenWhenCancelledMidDwell pins that tearing a run
// down while AC is off still brings AC back: a rack without mains is the one
// state nothing remote can recover from.
//
// The cancel is tied to the dwell step, not to a guessed delay from some
// earlier point: a cancel that landed before the cut would leave AC untouched
// and prove nothing. It is sent from outside the run a moment after the step,
// so the run is already blocked in the dwell; were the delay to lapse first,
// the dwell would still start cancelled and the outcome is the same --
// TestSleepCtxReturnsWhenCancelledMidSleep pins the blocked case exactly. The
// hour-long dwell means only that cancel can end the wait.
func TestCycleAllRestoresACEvenWhenCancelledMidDwell(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f2", "f3")
	rig.eng.acOffDwell = time.Hour
	// Watchdog: should the hook never fire, the run ends in seconds with
	// DeadlineExceeded rather than sitting out the hour.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Set on the run's goroutine, read only once its result is received.
	inDwell := false
	rig.eng.WithReporter(&hookReporter{onStep: func(name string) {
		if name != stepACOffDwell {
			return
		}
		inDwell = true
		if st, _ := rig.ac.Status(ctx); st.On {
			t.Errorf("dwell began with AC still on: %v", rig.seq.get())
		}
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	}})

	done := make(chan error, 1)
	go func() { done <- rig.eng.CycleAll(ctx, &rig.log) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("cycle still running 30s after starting: the cancelled dwell was not cut short: %v",
			rig.seq.get())
	}

	if !inDwell {
		t.Fatalf("the run never reached the dwell step %q (err = %v)\n%s", stepACOffDwell, err, rig.log.String())
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "power cycle interrupted") || !strings.Contains(err.Error(), "f3sctl power all on") {
		t.Errorf("err = %v, want it to say the cycle was interrupted and name `f3sctl power all on`", err)
	}
	assertACBackWithoutWake(t, rig)
}

// TestSleepCtxReturnsWhenCancelledMidSleep pins that a cancel arriving while
// sleepCtx is already blocked ends the wait at once. synctest makes "already
// blocked" exact: Wait returns only once the sleeper is parked in its select,
// and the bubble's clock shows no time passed before it returned.
func TestSleepCtxReturnsWhenCancelledMidSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		errc := make(chan error, 1)
		go func() { errc <- sleepCtx(ctx, time.Hour) }()

		synctest.Wait()
		cancel()
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Errorf("sleepCtx = %v, want context.Canceled", err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Errorf("sleepCtx returned after %s of fake time, want at once", waited)
		}
	})
}

// TestCycleAllReportsTheRestoreBeforeSwitching pins what a client polling
// job.json sees while mains comes back: a "restoring" step recorded before the
// switch, not "cutting" left standing through the restore. A restore that
// then fails would otherwise never show up in the job's progress at all.
func TestCycleAllReportsTheRestoreBeforeSwitching(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f2", "f3")
	steps := &recordingReporter{}
	rig.eng.WithReporter(steps)
	rig.ac.setErr = map[bool]error{true: errors.New("plug unreachable")}
	// Checked at the moment of the switch: the final step list alone would
	// also pass with the step recorded after the Set.
	rig.ac.onSet = func(on bool) {
		if !on {
			return
		}
		steps.mu.Lock()
		defer steps.mu.Unlock()
		if indexOf(steps.steps, "restoring f-host mains AC") < 0 {
			t.Errorf("AC switched on before \"restoring f-host mains AC\" was reported: %v", steps.steps)
		}
	}

	if err := rig.eng.CycleAll(context.Background(), &rig.log); err == nil {
		t.Fatal("cycle with a failing restore succeeded")
	}
	steps.mu.Lock()
	got := append([]string(nil), steps.steps...)
	steps.mu.Unlock()
	cut, restoring := indexOf(got, "cutting f-host mains AC"), indexOf(got, "restoring f-host mains AC")
	if cut < 0 || restoring < cut {
		t.Errorf("steps = %v, want \"restoring f-host mains AC\" after the cut", got)
	}
	// The dwell is a step of its own, so "cutting" does not stand through it.
	if dwell := indexOf(got, stepACOffDwell); dwell < cut || dwell > restoring {
		t.Errorf("steps = %v, want %q between the cut and the restore", got, stepACOffDwell)
	}
	if indexOf(got, "f-host mains AC restored") >= 0 {
		t.Errorf("steps = %v, claim AC was restored although the switch failed", got)
	}
}

// cancelOnCut returns a fakeAC hook that cancels the run's context the moment
// AC is cut -- the signal arriving while the cut is still in flight.
func cancelOnCut(cancel context.CancelFunc) func(bool) {
	return func(on bool) {
		if !on {
			cancel()
		}
	}
}

// assertACBackWithoutWake checks the end state every interrupted or failed
// cut must reach: the plug was cut and then switched back on, and no magic
// packet went out.
func assertACBackWithoutWake(t *testing.T, rig *cycleRig) {
	t.Helper()
	steps := rig.seq.get()
	acOff := indexOf(steps, "ac:false")
	if acOff < 0 {
		t.Errorf("AC was never cut: %v", steps)
	}
	if !rig.ac.state || indexOf(steps, "ac:true") < acOff {
		t.Errorf("AC not switched back on after the cut: %v", steps)
	}
	for _, s := range steps {
		if strings.HasPrefix(s, "wake:") {
			t.Errorf("woke a host after an interrupted cycle: %v", steps)
		}
	}
}

// TestCycleAllRestoresACWhenCancelledJustAfterTheCut: the cut succeeds with
// the cancel already pending, so the dwell must return at once and the
// restore still run -- and the error must say what state the rack is in.
func TestCycleAllRestoresACWhenCancelledJustAfterTheCut(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f2", "f3")
	rig.eng.acOffDwell = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rig.ac.onSet = cancelOnCut(cancel)

	err := rig.eng.CycleAll(ctx, &rig.log)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "power cycle interrupted") {
		t.Fatalf("err = %v, want a wrapped context.Canceled saying the cycle was interrupted", err)
	}
	assertACBackWithoutWake(t, rig)
}

// TestCycleAllRestoresACWhenTheCutFails is the non-cancelled variant: a cut
// that errors may still have switched the relay, so it is followed by a
// restore rather than trusting the error.
func TestCycleAllRestoresACWhenTheCutFails(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f2", "f3")
	boom := errors.New("read-back timed out")
	rig.ac.switchErr = map[bool]error{false: boom}

	err := rig.eng.CycleAll(context.Background(), &rig.log)
	if !errors.Is(err, boom) || errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cut failure and no cancellation", err)
	}
	assertACBackWithoutWake(t, rig)
}

// TestCycleAllReportsACutAndRestoreFailure covers the worst branch of
// cutAC: the cut fails and the restore that follows fails too. Nothing then
// proves AC is off -- usually both fail because the plug is unreachable --
// so the error must report what the plug says, or that its state is
// unknown, name `f3sctl ac status` before `f3sctl ac on`, and keep both
// causes reachable with errors.Is.
func TestCycleAllReportsACutAndRestoreFailure(t *testing.T) {
	cases := []struct {
		name      string
		statusErr error
		want      string
	}{
		{"plug unreachable", errors.New("no route to host"), "f-host AC is unknown"},
		// The relay did switch before the cut's read-back failed.
		{"plug answers", nil, "f-host AC is reported OFF"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newCycleRig(t, "f0", "f1", "f2", "f3")
			cutErr := errors.New("read-back timed out")
			restoreErr := errors.New("plug unreachable")
			rig.ac.switchErr = map[bool]error{false: cutErr}
			rig.ac.setErr = map[bool]error{true: restoreErr}
			rig.ac.statusErr = tc.statusErr

			err := rig.eng.CycleAll(context.Background(), &rig.log)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to say %q", err, tc.want)
			}
			msg := err.Error()
			if i, j := strings.Index(msg, "f3sctl ac status"), strings.Index(msg, "f3sctl ac on"); i < 0 || j < i {
				t.Errorf("err = %v, want `f3sctl ac status` named before `f3sctl ac on`", err)
			}
			if strings.Contains(msg, "still OFF") {
				t.Errorf("err = %v, must not claim AC is still off", err)
			}
			if !errors.Is(err, cutErr) || !errors.Is(err, restoreErr) {
				t.Errorf("err = %v, want both the cut and the restore failure wrapped", err)
			}
			for _, s := range rig.seq.get() {
				if strings.HasPrefix(s, "wake:") {
					t.Errorf("woke a host with AC in doubt: %v", rig.seq.get())
				}
			}
		})
	}
}

// hookReporter is a recordingReporter that also calls onStep for every step,
// so a test can act at a precise point of the sequence.
type hookReporter struct {
	recordingReporter
	onStep func(name string)
}

func (r *hookReporter) Step(name string) {
	r.recordingReporter.Step(name)
	if r.onStep != nil {
		r.onStep(name)
	}
}

// TestCutACHonoursACancelJustBeforeTheSwitch covers the last gap before the
// detached cut: a Ctrl-C landing after the dark check, while the cut step is
// being reported, must still leave the plug alone.
func TestCutACHonoursACancelJustBeforeTheSwitch(t *testing.T) {
	rig := newCycleRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rig.eng.WithReporter(&hookReporter{onStep: func(name string) {
		if name == "cutting f-host mains AC" {
			cancel()
		}
	}})

	err := rig.eng.cycleAC(ctx, &rig.log)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "AC left ON") {
		t.Fatalf("err = %v, want a wrapped context.Canceled saying AC was left on", err)
	}
	if steps := rig.seq.get(); len(steps) != 0 {
		t.Errorf("plug touched after the run was cancelled: %v", steps)
	}
}

// TestCycleAllInterruptedWhileWakingSaysACIsBack pins a cancel during the
// cycle's closing wake: AC was restored before it, and the error must say so
// on top of the wake's own interrupted wording.
func TestCycleAllInterruptedWhileWakingSaysACIsBack(t *testing.T) {
	rig := newCycleRig(t, "f0", "f1", "f2", "f3")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fans := &fakeFans{seq: rig.seq, state: true, onSet: func(on bool) {
		if on {
			cancel() // the wake has begun: fans first
		}
	}}
	rig.eng.fans = fans
	rig.eng.monitor = &fakeMonitor{unmuteGogios: abandonOnCancel}

	err := rig.eng.CycleAll(ctx, &rig.log)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "AC is back on") || !strings.Contains(err.Error(), "monitoring unmute") {
		t.Errorf("err = %v, want it to say AC is back on and how to clear the mute", err)
	}
	if !rig.ac.state {
		t.Errorf("AC off after an interrupted wake: %v", rig.seq.get())
	}
}

// TestCycleACCancelledBeforeTheCutLeavesACOn: a cancel between the shutdown
// and the cut must not cut, and must not be misreported as a busy rack (the
// dark check's probes, cut short, read as "unknown", which counts as busy).
func TestCycleACCancelledBeforeTheCutLeavesACOn(t *testing.T) {
	rig := newCycleRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := rig.eng.cycleAC(ctx, &rig.log)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "refusing") {
		t.Fatalf("err = %v, want a wrapped context.Canceled, not a refusal", err)
	}
	if !strings.Contains(err.Error(), "AC left ON") {
		t.Errorf("err = %v, want it to say AC was left on", err)
	}
	if steps := rig.seq.get(); len(steps) != 0 {
		t.Errorf("plug touched after the run was cancelled: %v", steps)
	}
}
