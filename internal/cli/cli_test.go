package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.buetow.org/f3sctl/internal/config"
	"git.buetow.org/f3sctl/internal/gogios"
	"git.buetow.org/f3sctl/internal/inventory"
	"git.buetow.org/f3sctl/internal/power"
	"git.buetow.org/f3sctl/internal/powertest"
)

// fHostIP is the address of the single f-host in the test inventory. Nothing
// ever contacts it: liveness is injected (see runCLI) and no test below reaches
// a code path that pings or dials a host.
const fHostIP = "192.0.2.1" // TEST-NET-1, reserved and never routed

// testConfig wires the CLI up to the fake plug and to a single f-host, with a
// Shelly password on disk so ResolveShellyPassword succeeds, an idle job state
// dir of its own and no API peers.
func testConfig(t *testing.T, s *powertest.FakeShelly) config.Config {
	t.Helper()

	pwFile := filepath.Join(t.TempDir(), "shelly_plug")
	if err := os.WriteFile(pwFile, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatalf("writing the Shelly password file: %v", err)
	}

	cfg := config.Default()
	cfg.ShellyPasswordFile = []string{pwFile}
	// The plug off guard's job check reads StateDir and asks PeerNodes: a
	// fresh, idle state dir and no peers keep it off the real /var/db/f3sctl
	// and pi0/pi1. Tests of that guard seed or add their own.
	cfg.StateDir = t.TempDir()
	cfg.PeerNodes = nil
	cfg.Inventory = inventory.Inventory{
		ShellyIP:   s.Addr(),
		ShellyACIP: s.Addr(),
		Hosts: []inventory.Host{
			{Name: "f0", Role: inventory.RoleF, IP: fHostIP, SSHPort: 22, SSHUser: "f3sctl"},
		},
	}
	return cfg
}

// fakeLiveness stands in for the ICMP probe behind the fan guard.
//
// Injecting it is what makes the guard testable at all: the real one shells out
// to ping(8), so "a host is up" would depend on the machine's network stack and
// on packets leaving the box. It also counts calls, so a test can assert the
// guard was not consulted rather than merely that it did not refuse.
//
// Not concurrency-safe: one CLI invocation consults it at most once, in the
// calling goroutine.
type fakeLiveness struct {
	up    []string
	calls int
}

func (f *fakeLiveness) hosts(context.Context) []string {
	f.calls++
	return f.up
}

// hostsUp returns a liveness probe reporting exactly these hosts as running.
// With no names it reports an idle rack.
func hostsUp(names ...string) *fakeLiveness { return &fakeLiveness{up: names} }

// runCLI drives one invocation with the fan guard's liveness probe replaced,
// and with the local interface list reporting this machine on the
// inventory's broadcast LAN, so a wake stays local wherever the tests run
// (wakeroute_test.go covers the off-LAN routing).
//
// It calls run rather than the exported Run because Run's only job is to pass
// zero runSeams, meaning the real probes. Everything under test --
// global flag parsing, dispatch, the guard, the plug -- is the same code path
// main takes.
func runCLI(t *testing.T, cfg config.Config, live *fakeLiveness, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runCLICtx(t, context.Background(), cfg, live, args...)
}

// runCLICtx is runCLI with the caller's context, standing in for the one main
// binds to SIGINT/SIGTERM.
func runCLICtx(t *testing.T, ctx context.Context, cfg config.Config, live *fakeLiveness,
	args ...string) (stdout, stderr string, err error) {

	t.Helper()
	var outBuf, errBuf bytes.Buffer
	err = run(ctx, cfg, args, &outBuf, &errBuf, nil, false,
		runSeams{liveHosts: live.hosts, interfaceAddrs: onLANOf(cfg.Inventory.Broadcast)})
	return outBuf.String(), errBuf.String(), err
}

// TestRunHonoursTheCallersContext pins that the context main binds to
// SIGINT/SIGTERM reaches the engine. Every local subcommand used to build its
// own context.Background(), so a signal could only kill the process -- and a
// `power all cycle` killed during its AC-off dwell left the rack without
// mains, because the restore power.Engine.cycleAC runs on cancellation was
// never given a cancellation to run on.
//
// An already-cancelled context must therefore stop the plug being switched: a
// build that substitutes its own context would switch it and succeed.
func TestRunHonoursTheCallersContext(t *testing.T) {
	cases := [][]string{
		{"ac", "on"},
		{"ac", "status"},
		{"fans", "on"},
		{"fans", "status"},
		// runPower: the wake switches the fans on first, so a context that
		// never reached the engine would switch the plug and succeed.
		{"power", "on"},
		{"power", "all", "on"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, false)
			cfg := localWakeConfig(t, shelly)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			_, _, err := runCLICtx(t, ctx, cfg, hostsUp(), args...)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if got := shelly.SetCalls(); len(got) != 0 {
				t.Errorf("Switch.Set calls = %v, want none on a cancelled context", got)
			}
		})
	}
}

// TestPlugOffGuardInterruptedIsNotARefusal: a Ctrl-C during fans off's or
// ac off's liveness probe makes its pings read as unknown -- i.e. running --
// which used to come back as "may still be running ... use --force". The
// guard must report the interruption instead, and switch nothing.
func TestPlugOffGuardInterruptedIsNotARefusal(t *testing.T) {
	for _, noun := range []string{"fans", "ac"} {
		t.Run(noun, func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, true)
			cfg := testConfig(t, shelly)
			ctx, cancel := context.WithCancel(context.Background())
			// The probe is where the signal lands; what it reports then is
			// what cancelled pings look like: everything "may be running".
			live := &fakeLiveness{up: []string{"f0"}}
			probe := func(c context.Context) []string { cancel(); return live.hosts(c) }

			var outBuf, errBuf bytes.Buffer
			err := run(ctx, cfg, []string{noun, "off"}, &outBuf, &errBuf, nil, false, runSeams{liveHosts: probe})
			if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "--force") {
				t.Fatalf("err = %v, want a wrapped context.Canceled, not a refusal", err)
			}
			if got := shelly.SetCalls(); len(got) != 0 {
				t.Errorf("Switch.Set calls = %v, want none", got)
			}
		})
	}
}

// TestGogiosLocalHonoursTheCallersContext is the same pin for runGogios: a
// cancelled context must stop the fetch before it reaches the server.
func TestGogiosLocalHonoursTheCallersContext(t *testing.T) {
	srv, hits := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
	cfg := gogiosTestConfig(t, srv)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := runCLICtx(t, ctx, cfg, hostsUp(), "--local", "gogios")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Errorf("server hit %d times, want none on a cancelled context", n)
	}
}

// TestFansOffForceSwitchesThePlugWhileAHostIsUp is the regression test for the
// bug where --force never reached the fans off guard (plugOff):
// parseGlobalFlags consumes it, so the old scan of the remaining arguments
// always found nothing and every `fans off --force` hit the refusal instead
// of switching the plug.
//
// The injected liveness reporting f0 up is what gives the test its teeth: any
// build that loses the flag on the way down consults the guard, sees a host
// running, and refuses.
func TestFansOffForceSwitchesThePlugWhileAHostIsUp(t *testing.T) {
	for _, flag := range []string{"--force", "-f"} {
		t.Run(flag, func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, true)
			cfg := testConfig(t, shelly)

			out, _, err := runCLI(t, cfg, hostsUp("f0"), "fans", "off", flag)
			if err != nil {
				t.Fatalf("fans off %s: %v", flag, err)
			}
			if got := shelly.SetCalls(); len(got) != 1 || got[0] {
				t.Fatalf("Switch.Set calls = %v, want exactly one with on=false", got)
			}
			if !strings.Contains(out, "rack fans: off") {
				t.Errorf("output = %q, want it to report the fans off", out)
			}
		})
	}
}

// TestFansOffForceBeforeTheVerbSwitchesThePlugWhileAHostIsUp checks the flag is
// honoured wherever it sits. parseGlobalFlags accepts global flags anywhere on
// purpose, so `--force fans off` must behave exactly like `fans off --force`.
func TestFansOffForceBeforeTheVerbSwitchesThePlugWhileAHostIsUp(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	if _, _, err := runCLI(t, cfg, hostsUp("f0"), "--force", "fans", "off"); err != nil {
		t.Fatalf("--force fans off: %v", err)
	}
	if got := shelly.SetCalls(); len(got) != 1 || got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=false", got)
	}
}

// TestFansOffWithoutForceRefusesWhileAHostIsUp is the other half of the fix:
// threading the flag through must not weaken the thermal guard.
func TestFansOffWithoutForceRefusesWhileAHostIsUp(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	_, _, err := runCLI(t, cfg, hostsUp("f0"), "fans", "off")
	if err == nil {
		t.Fatal("fans off succeeded while a host was up; the guard did not fire")
	}
	if !strings.Contains(err.Error(), "refusing to switch the rack fans off") {
		t.Errorf("error = %v, want the refusal", err)
	}
	if !strings.Contains(err.Error(), "f0") {
		t.Errorf("error = %v, want it to name the host that is still up", err)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none: the plug must be untouched", got)
	}
}

// TestFansOffWithNothingUpNeedsNoForce checks the guard only stands in the way
// when it has a reason to: an idle rack switches off without ceremony.
func TestFansOffWithNothingUpNeedsNoForce(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	if _, _, err := runCLI(t, cfg, hostsUp(), "fans", "off"); err != nil {
		t.Fatalf("fans off with no host up: %v", err)
	}
	if got := shelly.SetCalls(); len(got) != 1 || got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=false", got)
	}
}

// TestFansOffReportsAnUnreachablePlug pins that a plug that cannot be reached
// is an error, not a shrug. `power off` switches the fans off as its last step
// and reports the run as failed if this fails, so swallowing it would claim a
// rack was safely shut down with the fans still spinning.
func TestFansOffReportsAnUnreachablePlug(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)
	shelly.Unplug()

	out, _, err := runCLI(t, cfg, hostsUp(), "fans", "off")
	if err == nil {
		t.Fatal("fans off succeeded against an unreachable plug")
	}
	if !strings.Contains(err.Error(), "reaching the Shelly plug") {
		t.Errorf("error = %v, want it to say the plug could not be reached", err)
	}
	if out != "" {
		t.Errorf("output = %q, want nothing: the fans were not switched", out)
	}
}

// TestFansOnSwitchesThePlugOnEvenWhileHostsAreUp pins that switching the fans
// on is never gated. There is no guard on this path at all -- more cooling is
// never the risky direction -- so --force has no business here and liveness is
// not consulted.
func TestFansOnSwitchesThePlugOnEvenWhileHostsAreUp(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	cfg := testConfig(t, shelly)
	live := hostsUp("f0")

	out, _, err := runCLI(t, cfg, live, "fans", "on")
	if err != nil {
		t.Fatalf("fans on: %v", err)
	}
	if got := shelly.SetCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=true", got)
	}
	if !strings.Contains(out, "rack fans: on") {
		t.Errorf("output = %q, want it to report the fans on", out)
	}
	if live.calls != 0 {
		t.Errorf("liveness consulted %d times, want none: the on path has no guard", live.calls)
	}
}

// TestACOffRefusesWhileAHostIsUp pins the AC hard-cut guard: shelly2 cuts
// mains to every f-host, so an answering host must block ac off without
// --force.
func TestACOffRefusesWhileAHostIsUp(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	_, _, err := runCLI(t, cfg, hostsUp("f0"), "ac", "off")
	if err == nil {
		t.Fatal("ac off succeeded while a host was up; the guard did not fire")
	}
	if !strings.Contains(err.Error(), "refusing to cut f-host AC") {
		t.Errorf("error = %v, want a refusal mentioning f-host AC", err)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Fatalf("Switch.Set calls = %v, want none", got)
	}
}

// TestACOffForceCutsWhileAHostIsUp is the escape hatch for a deliberate hard
// cut after (or instead of) a graceful shutdown.
func TestACOffForceCutsWhileAHostIsUp(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	out, _, err := runCLI(t, cfg, hostsUp("f0"), "ac", "off", "--force")
	if err != nil {
		t.Fatalf("ac off --force: %v", err)
	}
	if got := shelly.SetCalls(); len(got) != 1 || got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=false", got)
	}
	if !strings.Contains(out, "f-host AC: off") {
		t.Errorf("output = %q, want it to report AC off", out)
	}
}

// TestACOnRestoresEvenWhileHostsAreUp pins that restoring AC is never gated.
func TestACOnRestoresEvenWhileHostsAreUp(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	cfg := testConfig(t, shelly)
	live := hostsUp("f0")

	out, _, err := runCLI(t, cfg, live, "ac", "on")
	if err != nil {
		t.Fatalf("ac on: %v", err)
	}
	if got := shelly.SetCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=true", got)
	}
	if !strings.Contains(out, "f-host AC: on") {
		t.Errorf("output = %q, want it to report AC on", out)
	}
	if live.calls != 0 {
		t.Errorf("liveness consulted %d times, want none", live.calls)
	}
}

// TestACRejectsTrailingArgs mirrors the fans iz0 regression for the ac noun.
func TestACRejectsTrailingArgs(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	out, errOut, err := runCLI(t, cfg, hostsUp(), "ac", "on", "f0")
	if err == nil {
		t.Fatal("ac on f0 succeeded; trailing args must be a usage error")
	}
	if !strings.Contains(err.Error(), `unknown ac command "on f0"`) {
		t.Errorf("error = %v, want unknown ac command", err)
	}
	if !strings.Contains(errOut, "f3sctl ac") {
		t.Errorf("stderr = %q, want usage mentioning ac", errOut)
	}
	if out != "" {
		t.Errorf("stdout = %q, want nothing", out)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none", got)
	}
}

// TestFansWithNoVerbPrintsUsage pins that a bare `fans` is a usage error and
// says so on stderr, rather than being read as some default verb.
func TestFansWithNoVerbPrintsUsage(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	out, errOut, err := runCLI(t, cfg, hostsUp("f0"), "fans")
	if err != errUsage {
		t.Fatalf("error = %v, want errUsage", err)
	}
	if !strings.Contains(errOut, "f3sctl fans off") {
		t.Errorf("stderr = %q, want the usage text", errOut)
	}
	if out != "" {
		t.Errorf("stdout = %q, want usage on stderr only", out)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none", got)
	}
}

// TestUnknownFansVerbPrintsUsage pins that a misspelled verb fails loudly and
// leaves the plug alone. The package doc makes a point of rejecting retired
// wol-f3s spellings outright; guessing at "fans of" would undo that.
func TestUnknownFansVerbPrintsUsage(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)

	out, errOut, err := runCLI(t, cfg, hostsUp("f0"), "fans", "of")
	if err == nil {
		t.Fatal("fans of succeeded; an unknown verb must be an error")
	}
	if !strings.Contains(err.Error(), `unknown fans command "of"`) {
		t.Errorf("error = %v, want it to name the unknown verb", err)
	}
	if !strings.Contains(errOut, "f3sctl fans off") {
		t.Errorf("stderr = %q, want the usage text", errOut)
	}
	if out != "" {
		t.Errorf("stdout = %q, want usage on stderr only", out)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none", got)
	}
}

// TestFansRejectsTrailingArgs is the regression test for the iz0 bug: fans has
// no per-host concept, so the fans command used to resolve its verb from
// args[0] alone and silently drop everything after it. "fans on f0" switched the WHOLE
// rack's fans on and discarded "f0" -- a misleading success (the action named
// did happen) rather than a wrong target, but the same "malformed spelling
// silently reinterpreted" hazard hy0 fixed for power. Every case here must be
// a usage error with the plug left untouched, exactly like an unknown verb.
func TestFansRejectsTrailingArgs(t *testing.T) {
	for _, args := range [][]string{
		{"on", "f0"},
		{"off", "f0"},
		{"status", "f0"},
		{"on", "f0", "f1"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, true)
			cfg := testConfig(t, shelly)

			out, errOut, err := runCLI(t, cfg, hostsUp(), append([]string{"fans"}, args...)...)
			if err == nil {
				t.Fatalf("fans %s succeeded; trailing args must be a usage error", strings.Join(args, " "))
			}
			want := fmt.Sprintf("unknown fans command %q", strings.Join(args, " "))
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
			if !strings.Contains(errOut, "f3sctl fans off") {
				t.Errorf("stderr = %q, want the usage text", errOut)
			}
			if out != "" {
				t.Errorf("stdout = %q, want nothing: no fans action may have run", out)
			}
			if got := shelly.SetCalls(); len(got) != 0 {
				t.Errorf("Switch.Set calls = %v, want none: the fan plug must be untouched", got)
			}
		})
	}
}

// TestFansStatusReportsThePlugWithoutTouchingIt pins the read-only verb: it
// reports the plug's current state, switches nothing, and never consults the
// liveness probe -- there is no guard on a read.
func TestFansStatusReportsThePlugWithoutTouchingIt(t *testing.T) {
	for _, on := range []bool{true, false} {
		name := "off"
		if on {
			name = "on"
		}
		t.Run(name, func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, on)
			cfg := testConfig(t, shelly)
			live := hostsUp("f0")

			out, _, err := runCLI(t, cfg, live, "fans", "status")
			if err != nil {
				t.Fatalf("fans status: %v", err)
			}
			if want := "rack fans: " + name; !strings.Contains(out, want) {
				t.Errorf("output = %q, want it to contain %q", out, want)
			}
			if !strings.Contains(out, shelly.Addr()) {
				t.Errorf("output = %q, want it to name the plug at %s", out, shelly.Addr())
			}
			if got := shelly.SetCalls(); len(got) != 0 {
				t.Errorf("Switch.Set calls = %v, want none: status must not switch", got)
			}
			if live.calls != 0 {
				t.Errorf("liveness consulted %d times, want none: status has no guard", live.calls)
			}
		})
	}
}

// TestMonitoringRejectsTrailingArgs is the monitoring half of the iz0
// regression: runMonitoring used to resolve its verb from args[0] alone and
// silently drop everything after it. "monitoring mute junk" muted Gogios and
// discarded "junk" instead of failing. None of these route to the API --
// isMonitoring requires the single word right after "monitoring" to be a real
// verb, so a trailing token also fails that check and the command reaches
// runMonitoring's own validation locally, which is what this test pins.
func TestMonitoringRejectsTrailingArgs(t *testing.T) {
	for _, args := range [][]string{
		{"mute", "junk"},
		{"unmute", "junk"},
		{"status", "junk"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			cfg := testConfig(t, powertest.NewFakeShelly(t, true))

			out, errOut, err := runCLI(t, cfg, hostsUp(), append([]string{"monitoring"}, args...)...)
			if err == nil {
				t.Fatalf("monitoring %s succeeded; trailing args must be a usage error", strings.Join(args, " "))
			}
			want := fmt.Sprintf("unknown monitoring command %q", strings.Join(args, " "))
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
			if !strings.Contains(errOut, "f3sctl monitoring mute") {
				t.Errorf("stderr = %q, want the usage text", errOut)
			}
			if out != "" {
				t.Errorf("stdout = %q, want nothing: no monitoring action may have run", out)
			}
		})
	}
}

// TestRunFallsBackToTheEngineProbeWhenNoLivenessIsInjected covers the nil
// default in runPlug, the single line stopping the exported entry points from
// calling a nil function: Run and RunLocal both pass a nil liveHostsFunc, so
// without the fallback `f3sctl fans off` panics in plugOff -- on the thermal
// guard path, the one that must never fail open or crash.
//
// It has to drive the exported Run, not runCLI: runCLI takes a *fakeLiveness
// and always passes its non-nil method value, so it cannot express "nothing was
// injected". The inventory is emptied so the real Engine.LiveHosts has no
// f-host to probe: no packet leaves the box, and the engine's guard fails safe
// on an empty group, reporting the rack as running. That refusal can only come
// from the engine fallback, so it proves the fallback ran -- and that the plug
// was left alone proves the guard still guards.
func TestRunFallsBackToTheEngineProbeWhenNoLivenessIsInjected(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := testConfig(t, shelly)
	cfg.Inventory.Hosts = nil

	var outBuf, errBuf bytes.Buffer
	err := Run(context.Background(), cfg, []string{"fans", "off"}, &outBuf, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "no hosts configured") {
		t.Fatalf("fans off with no liveness injected: err = %v, want the engine guard's empty-group refusal", err)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Fatalf("Switch.Set calls = %v, want none: the guard refused", got)
	}
}

// TestParseGlobalFlagsConsumesForce pins down why plugOff cannot re-derive the
// flag from its arguments: it is gone by the time any command sees them. If
// this ever changes, the threading in run/runPlug should be revisited rather
// than quietly duplicated.
func TestParseGlobalFlagsConsumesForce(t *testing.T) {
	rest, flags := parseGlobalFlags([]string{"fans", "off", "--force"})
	if !flags.force {
		t.Error("--force was not parsed into flags.force")
	}
	if want := []string{"fans", "off"}; !slices.Equal(rest, want) {
		t.Errorf("rest = %v, want %v: --force must not reach the command", rest, want)
	}
}

// powerConfig is the base inventory for wake routing and host selection.
//
// Two f-hosts, because f0 and f2 are what tell the three wake spellings apart:
// `power on` takes the power group (f0, no f2), `power all on` every f-host,
// `power f2 on` just the one named. MACs so Engine.Wake has a packet to build,
// and a loopback broadcast address so the packet goes to 127.0.0.1:9 instead of
// out of the machine -- UDP to a discard port nobody listens on, needing no
// privileges and reaching no host.
//
// Port zero keeps the SSH readiness probe on a silent loopback endpoint
// unless localWakeConfig supplies a listener.
func powerConfig(t *testing.T, s *powertest.FakeShelly) config.Config {
	t.Helper()
	cfg := testConfig(t, s)
	cfg.UnmuteTimeout = config.Duration(2 * time.Second)
	cfg.Inventory.Broadcast = "127.0.0.1"
	cfg.Inventory.Hosts = []inventory.Host{
		{Name: "f0", Role: inventory.RoleF, IP: "127.0.0.1", MAC: "00:11:22:33:44:50", SSHUser: "f3sctl"},
		{Name: "f2", Role: inventory.RoleF, IP: "127.0.0.1", MAC: "00:11:22:33:44:53", SSHUser: "f3sctl", Standalone: true},
	}
	return cfg
}

// localWakeConfig lets the CLI resolve a readable test key and confirm guest
// starts without cluster probes. Both hosts answer the bare TCP readiness
// check, so a mistaken vm-start on standalone f2 is visible in the log too.
func localWakeConfig(t *testing.T, s *powertest.FakeShelly) config.Config {
	t.Helper()
	cfg := powerConfig(t, s)
	cfg.SSHIdentity = configWithIdentity(t, true).SSHIdentity
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	for i := range cfg.Inventory.Hosts {
		cfg.Inventory.Hosts[i].SSHPort = listener.Addr().(*net.TCPAddr).Port
	}

	dir := t.TempDir()
	const ssh = `#!/bin/sh
case "$*" in
    *" vm-start") echo vm-start ;;
    *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(ssh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return cfg
}

func TestPowerHostsOnHelp(t *testing.T) {
	_, after, _ := strings.Cut(usage, "f3sctl power hosts on")
	help, _, _ := strings.Cut(after, "f3sctl power vms on")
	for _, want := range []string{"skip explicit guest starts", "r2 autostarts on f3", "Gogios unchanged"} {
		if !strings.Contains(help, want) {
			t.Errorf("power hosts on help missing %q: %s", want, help)
		}
	}
}

// TestPowerRejectsMalformedSpellings is the regression test for the bug where
// `power` dispatched on its first word alone and dropped whatever followed:
// `power on f2` ran the CLUSTER-WIDE wake and discarded "f2", and
// `power off f3` powered the whole cluster off. The documented per-host
// spelling is `power f2 on`, so writing the words the other way round is an
// ordinary slip -- and it was answered by doing something far larger than
// asked, silently.
//
// Each case asserts both halves: a usage error comes back, AND nothing was
// done. "Nothing was done" is checked at the plug and at stdout, which is what
// gives the test its teeth -- every cluster-wide verb touches the fan plug
// (on before waking, off once the rack is idle), and every per-host verb and
// the status table print. A build with the old dispatch fails on those, not
// merely on the error text.
func TestPowerRejectsMalformedSpellings(t *testing.T) {
	// None of these route to the API: isShutdown only matches `power off` and
	// `power <host> off`, so they all reach runPower locally, which is exactly
	// where the misreading used to happen.
	//
	// "on off" and "status off" are here specifically for the routing bug: the
	// old isShutdown checked only that a 3-token command ended in "off",
	// ignoring the middle word, so both were misclassified as legitimate
	// shutdowns and sent to runRemote instead of ever reaching runPower's
	// validation -- producing a confusing API-key/HTTP error here rather than
	// the "unknown power command" this test asserts on. See TestIsShutdown
	// AgreesWithPowerActionFor below for the direct unit-level check.
	for _, args := range [][]string{
		{"on", "f2"},
		{"off", "f3"},
		{"on", "all"},
		{"off", "all"},
		{"status", "f0"},
		{"status", "all"},
		{"on", "f0", "f1"},
		{"f0", "on", "off"},
		{"all", "on", "off"},
		{"on", "off"},
		{"status", "off"},
		// Only the whole set cycles: there is no per-host or cluster-only
		// cycle, because the AC plug feeds every f-host at once.
		{"cycle"},
		{"f1", "cycle"},
		{"cycle", "all"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			shelly := powertest.NewFakeShelly(t, true)
			cfg := powerConfig(t, shelly)

			out, errOut, err := runCLI(t, cfg, hostsUp(), append([]string{"power"}, args...)...)
			if err == nil {
				t.Fatalf("power %s succeeded; a malformed spelling must be a usage error",
					strings.Join(args, " "))
			}
			want := fmt.Sprintf("unknown power command %q", strings.Join(args, " "))
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
			if !strings.Contains(errOut, "f3sctl power f0|f1|f2|f3 on") {
				t.Errorf("stderr = %q, want the usage text showing the per-host spelling", errOut)
			}
			if out != "" {
				t.Errorf("stdout = %q, want nothing: no power action may have run", out)
			}
			if got := shelly.SetCalls(); len(got) != 0 {
				t.Errorf("Switch.Set calls = %v, want none: the fan plug must be untouched", got)
			}
		})
	}
}

// TestIsShutdownAgreesWithPowerActionFor is the direct unit-level regression
// test for the routing bug: isShutdown used to check only that a 3-token
// command ended in "off", ignoring args[1] entirely, so
// isShutdown([]string{"power", "on", "off"}) and
// isShutdown([]string{"power", "status", "off"}) both came back true --
// misreading a malformed spelling as a legitimate shutdown and sending it to
// runRemote before powerActionFor ever saw it. It must agree with
// powerActionFor on every case here: shutdown if and only if
// powerActionFor(args[1:]) resolves and the verb it names is "off" or
// "cycle" (a cycle starts with a full shutdown).
func TestIsShutdownAgreesWithPowerActionFor(t *testing.T) {
	for _, args := range [][]string{
		{"power", "off"},
		{"power", "on"},
		{"power", "status"},
		{"power", "all", "off"},
		{"power", "all", "on"},
		{"power", "all", "cycle"},
		{"power", "f2", "cycle"},
		{"power", "f2", "off"},
		{"power", "f2", "on"},
		{"power", "on", "off"},     // the misclassified spelling
		{"power", "status", "off"}, // the other misclassified spelling
		{"power", "off", "on"},
		{"power", "on", "f2"},
		{"power", "off", "f3"},
		{"monitoring", "mute"},
		{},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var want bool
			if len(args) > 0 && args[0] == "power" {
				sp, ok := parsePowerArgs(args[1:])
				want = ok && (sp.verb == "off" || sp.verb == "cycle")
			}
			if got := isShutdown(args); got != want {
				t.Errorf("isShutdown(%v) = %v, want %v", args, got, want)
			}
		})
	}

	// The two malformed spellings the reviewer verified concretely: neither
	// may be classified as a shutdown, or globalFlags.useAPI routes them to
	// the API before powerActionFor ever gets a look.
	for _, args := range [][]string{
		{"power", "on", "off"},
		{"power", "status", "off"},
	} {
		if isShutdown(args) {
			t.Errorf("isShutdown(%v) = true, want false: not a real shutdown spelling", args)
		}
		if (globalFlags{}).useAPI(args) {
			t.Errorf("globalFlags{}.useAPI(%v) = true, want false: must stay local and hit powerActionFor's validation", args)
		}
	}
}

// TestPowerOnWakesThePowerGroupOnly pins the bare cluster wake: fans first,
// then a magic packet to every host of the power group -- which excludes f2.
func TestPowerOnWakesThePowerGroupOnly(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	cfg := localWakeConfig(t, shelly)

	out, _, err := runCLI(t, cfg, hostsUp(), "power", "on")
	if err != nil {
		t.Fatalf("power on: %v", err)
	}
	if got := shelly.SetCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=true: fans go on first", got)
	}
	if !strings.Contains(out, "magic packet to f0") {
		t.Errorf("output = %q, want f0 woken", out)
	}
	if strings.Contains(out, "magic packet to f2") {
		t.Errorf("output = %q, want f2 left alone: it is not in the power group", out)
	}
	if !strings.Contains(out, "f0: vm-start") {
		t.Errorf("output = %q, want f0's guest started", out)
	}
}

// TestPowerAllOnWakesEveryFHost pins that the two-word group spelling still
// resolves to the whole-rack wake, f2 included -- the case `power on f2` used
// to be silently confused with.
func TestPowerAllOnWakesEveryFHost(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	cfg := localWakeConfig(t, shelly)

	out, _, err := runCLI(t, cfg, hostsUp(), "power", "all", "on")
	if err != nil {
		t.Fatalf("power all on: %v", err)
	}
	if got := shelly.SetCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("Switch.Set calls = %v, want exactly one with on=true: fans go on first", got)
	}
	for _, host := range []string{"f0", "f2"} {
		if !strings.Contains(out, "magic packet to "+host) {
			t.Errorf("output = %q, want %s woken too", out, host)
		}
	}
	if !strings.Contains(out, "f0: vm-start") || strings.Contains(out, "f2: vm-start") {
		t.Errorf("output = %q, want only f0's guest started", out)
	}
}

// TestPowerHostOnWakesThatHostAlone pins the documented per-host spelling: one
// packet, to the host named, and the fan plug untouched.
func TestPowerHostOnWakesThatHostAlone(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	cfg := powerConfig(t, shelly)

	out, _, err := runCLI(t, cfg, hostsUp(), "power", "f2", "on")
	if err != nil {
		t.Fatalf("power f2 on: %v", err)
	}
	if !strings.Contains(out, "magic packet to f2") {
		t.Errorf("output = %q, want f2 woken", out)
	}
	if strings.Contains(out, "magic packet to f0") {
		t.Errorf("output = %q, want only the named host woken", out)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none: a single host does not own the rack fans", got)
	}
}

// TestPowerHostOnRejectsAnUnknownHost pins that the host name reaches the
// engine rather than being dropped: a name no inventory knows must fail, and
// name it.
func TestPowerHostOnRejectsAnUnknownHost(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, false)
	cfg := powerConfig(t, shelly)

	_, _, err := runCLI(t, cfg, hostsUp(), "power", "f9", "on")
	if err == nil {
		t.Fatal("power f9 on succeeded; f9 is in no inventory")
	}
	if !strings.Contains(err.Error(), `unknown host "f9"`) {
		t.Errorf("error = %v, want it to name the unknown host", err)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none", got)
	}
}

// TestPowerStatusPrintsTheTable pins the read-only verb in its only accepted
// arity. The inventory is emptied so ProbeAll has no host to ping: the table
// header and the fan line are what this is about, and nothing leaves the box.
func TestPowerStatusPrintsTheTable(t *testing.T) {
	shelly := powertest.NewFakeShelly(t, true)
	cfg := powerConfig(t, shelly)
	cfg.Inventory.Hosts = nil

	out, _, err := runCLI(t, cfg, hostsUp(), "power", "status")
	if err != nil {
		t.Fatalf("power status: %v", err)
	}
	if !strings.Contains(out, "HOST") {
		t.Errorf("output = %q, want the status table", out)
	}
	if !strings.Contains(out, "rack fans: on") {
		t.Errorf("output = %q, want the fan state", out)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none: status must not switch", got)
	}
}

// TestPowerActionForCoversEveryAcceptedSpelling is the table's own test: it
// pins which spellings resolve to an action at all and which are rejected.
// It does NOT tell the accepted spellings apart from one another -- a
// non-nil action and no error looks the same whether powerActionFor bound
// On or Off, which is exactly what TestPowerActionForBindsTheRightMethod
// below is for.
func TestPowerActionForCoversEveryAcceptedSpelling(t *testing.T) {
	for _, args := range [][]string{
		{"status"}, {"on"}, {"off"},
		{"all", "on"}, {"all", "off"},
		{"f0", "on"}, {"f0", "off"}, {"f2", "on"}, {"f2", "off"},
	} {
		act, err := powerActionFor(args)
		if err != nil {
			t.Errorf("powerActionFor(%v) = %v, want it accepted", args, err)
		}
		if err == nil && act == nil {
			t.Errorf("powerActionFor(%v) returned no action and no error", args)
		}
	}

	for _, args := range [][]string{
		{}, {"onn"}, {"on", "off"}, {"all"}, {"f0"}, {"status", "f0"},
		{"on", "f2"}, {"off", "f3"}, {"all", "on", "off"},
		// A verb where a host name belongs.
		{"off", "on"}, {"status", "on"},
	} {
		if _, err := powerActionFor(args); err == nil {
			t.Errorf("powerActionFor(%v) accepted a spelling nothing documents", args)
		}
	}
}

func TestPowerActionForRejectsMalformedTargets(t *testing.T) {
	for _, args := range [][]string{
		{"hosts", "off"}, {"vms", "off"},
		{"", "on"}, {"", "off"},
		{"cycle", "on"}, {"power", "off"}, {"fans", "off"}, {"ac", "on"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			act, err := powerActionFor(args)
			if err == nil || !strings.Contains(err.Error(), "unknown power command") {
				t.Errorf("powerActionFor(%q) error = %v, want unknown power command", args, err)
			}
			spy := &spyEngine{}
			if act != nil {
				t.Errorf("powerActionFor(%q) returned an action", args)
				_ = act(context.Background(), spy, io.Discard)
			}
			if len(spy.calls) != 0 {
				t.Errorf("calls = %v, want none", spy.calls)
			}
		})
	}
}

// spyEngine is a fake powerEngine that only records which method ran and
// with what host argument, standing in for a genuine *power.Engine so
// TestPowerActionForBindsTheRightMethod can pin exactly which Engine method
// powerActionFor bound to a given spelling.
//
// It exists because Off, OffAll and OffHost dial real SSH connections on a
// genuine *power.Engine -- driving those over the network is not an option
// for a hermetic unit test -- and because a method-swap mutation (binding
// the "off" slot to On instead of Off) has the identical func signature as
// the correct binding, so nothing short of actually calling the resolved
// action can tell the two apart.
type spyEngine struct {
	calls []string
	hosts []string
}

func (s *spyEngine) On(context.Context, io.Writer) error     { return s.record("On", "") }
func (s *spyEngine) Off(context.Context, io.Writer) error    { return s.record("Off", "") }
func (s *spyEngine) OnAll(context.Context, io.Writer) error  { return s.record("OnAll", "") }
func (s *spyEngine) OffAll(context.Context, io.Writer) error { return s.record("OffAll", "") }
func (s *spyEngine) CycleAll(context.Context, io.Writer) error {
	return s.record("CycleAll", "")
}

func (s *spyEngine) OnHostsOnly(context.Context, io.Writer) error {
	return s.record("OnHostsOnly", "")
}

func (s *spyEngine) StartVMs(context.Context, io.Writer) error {
	return s.record("StartVMs", "")
}

func (s *spyEngine) OnHost(_ context.Context, _ io.Writer, name string) error {
	return s.record("OnHost", name)
}

func (s *spyEngine) OffHost(_ context.Context, _ io.Writer, name string) error {
	return s.record("OffHost", name)
}

func (s *spyEngine) ProbeAll(context.Context) []power.HostStatus {
	_ = s.record("ProbeAll", "")
	return nil
}

func (s *spyEngine) FansStatus(context.Context) (power.FansState, error) {
	return power.FansState{}, nil
}

func (s *spyEngine) ACStatus(context.Context) (power.ACState, error) {
	return power.ACState{}, nil
}

func (s *spyEngine) record(call, host string) error {
	s.calls = append(s.calls, call)
	if host != "" {
		s.hosts = append(s.hosts, host)
	}
	return nil
}

// TestPowerActionForBindsTheRightMethod invokes each resolved powerAction
// against a spy engine and asserts which method actually ran. This is the
// regression test for a method-swap mutation on the off side (e.g. binding
// the "off" slot to powerEngine.On): TestPowerActionForCoversEveryAccepted
// Spelling above only checks that powerActionFor returns a non-nil action and
// no error, which looks identical either way. The on side already gets this
// for free from the end-to-end tests above, which pin it by which hosts get
// woken; the off side cannot be driven the same way without real SSH, so it
// needs the spy instead.
func TestPowerActionForBindsTheRightMethod(t *testing.T) {
	tests := []struct {
		args []string
		call string
		host string
	}{
		{[]string{"status"}, "ProbeAll", ""},
		{[]string{"on"}, "On", ""},
		{[]string{"off"}, "Off", ""},
		{[]string{"all", "on"}, "OnAll", ""},
		{[]string{"all", "off"}, "OffAll", ""},
		{[]string{"all", "cycle"}, "CycleAll", ""},
		{[]string{"hosts", "on"}, "OnHostsOnly", ""},
		{[]string{"vms", "on"}, "StartVMs", ""},
		{[]string{"f0", "on"}, "OnHost", "f0"},
		{[]string{"f0", "off"}, "OffHost", "f0"},
		{[]string{"f2", "on"}, "OnHost", "f2"},
		{[]string{"f2", "off"}, "OffHost", "f2"},
	}

	for _, tt := range tests {
		t.Run(strings.Join(tt.args, "_"), func(t *testing.T) {
			act, err := powerActionFor(tt.args)
			if err != nil {
				t.Fatalf("powerActionFor(%v): %v", tt.args, err)
			}

			spy := &spyEngine{}
			if err := act(context.Background(), spy, io.Discard); err != nil {
				t.Fatalf("action for %v: %v", tt.args, err)
			}

			if len(spy.calls) != 1 || spy.calls[0] != tt.call {
				t.Errorf("calls = %v, want [%s]", spy.calls, tt.call)
			}
			if tt.host != "" && (len(spy.hosts) != 1 || spy.hosts[0] != tt.host) {
				t.Errorf("hosts = %v, want [%s]", spy.hosts, tt.host)
			}
		})
	}
}

// TestParseGogiosArgsValidatesSpellings pins the whole `gogios` grammar in
// one table: every documented spelling parses to the spelling it names, and
// every plausible malformed one (trailing junk, a missing "detail" name, a
// half-written "cache clear") is rejected rather than guessed at.
func TestParseGogiosArgsValidatesSpellings(t *testing.T) {
	tests := []struct {
		args []string
		want gogiosSpelling
		ok   bool
	}{
		{nil, gogiosSpelling{verb: "status"}, true},
		{[]string{"status"}, gogiosSpelling{verb: "status"}, true},
		{[]string{"critical"}, gogiosSpelling{verb: "critical"}, true},
		{[]string{"warning"}, gogiosSpelling{verb: "warning"}, true},
		{[]string{"unknown"}, gogiosSpelling{verb: "unknown"}, true},
		{[]string{"stale"}, gogiosSpelling{verb: "stale"}, true},
		{[]string{"suppressed"}, gogiosSpelling{verb: "suppressed"}, true},
		{[]string{"ok"}, gogiosSpelling{verb: "ok"}, true},
		{[]string{"detail", "x"}, gogiosSpelling{verb: "detail", name: "x"}, true},
		{[]string{"detail", "Check", "Ping6", "r1"}, gogiosSpelling{verb: "detail", name: "Check Ping6 r1"}, true},
		{[]string{"cache", "clear"}, gogiosSpelling{verb: "cache-clear"}, true},

		{[]string{"bogus"}, gogiosSpelling{}, false},
		{[]string{"status", "junk"}, gogiosSpelling{}, false},
		{[]string{"critical", "junk"}, gogiosSpelling{}, false},
		{[]string{"detail"}, gogiosSpelling{}, false},
		{[]string{"cache"}, gogiosSpelling{}, false},
		{[]string{"cache", "junk"}, gogiosSpelling{}, false},
		{[]string{"cache", "clear", "junk"}, gogiosSpelling{}, false},
	}

	for _, tt := range tests {
		name := strings.Join(tt.args, "_")
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			got, ok := parseGogiosArgs(tt.args)
			if ok != tt.ok || got != tt.want {
				t.Errorf("parseGogiosArgs(%v) = %+v, %v, want %+v, %v", tt.args, got, ok, tt.want, tt.ok)
			}
		})
	}
}

// gogiosReportJSON is a small, valid Gogios report fixture for the local-path
// tests below: one unhandled CRITICAL, one stale WARNING (lifecycle stale,
// severity WARNING), one suppressed UNKNOWN (lifecycle suppressed, severity
// UNKNOWN -- the other lifecycle-vs-severity case gogios.Report.ChecksFor's
// split exists for), a suppressed CRITICAL, and one OK. The summary counts
// leave both suppressed checks out, as Gogios's countBy does. The unhandled
// CRITICAL just changed, so -- as Gogios writes it -- it is also listed in
// "statusChanged". Mirrors the shape
// internal/gogios/gogios_test.go's own fixture documents.
const gogiosReportJSON = `{
  "subject": "GOGIOS Report [C:1 W:1 U:0 S:1 SU:2 OK:1]",
  "lastUpdated": "2026-08-27T08:58:18+02:00",
  "summary": {"critical":1,"warning":1,"unknown":0,"stale":1,"suppressed":2,"ok":1},
  "sections": {
    "statusChanged": [{"name":"Check Ping6 r1.wg0.wan.buetow.org","status":"CRITICAL","prevStatus":"OK","output":"timed out","epoch":1}],
    "unhandled": [{"name":"Check Ping6 r1.wg0.wan.buetow.org","status":"CRITICAL","output":"timed out","epoch":1}],
    "stale": [{"name":"Check SWAP blowfish","status":"WARNING","output":"SWAP WARNING","epoch":2,"lastCheckedAgeSeconds":99999}],
    "suppressed": [
      {"name":"Check Disk fishfinger","status":"UNKNOWN","output":"no data","epoch":3},
      {"name":"Check Load r2.wg0.wan.buetow.org","status":"CRITICAL","output":"load 42","epoch":5}
    ],
    "ok": [{"name":"Check Ping4 master.buetow.org","status":"OK","output":"PING OK","epoch":4}]
  }
}`

// gogiosFakeServer serves body for every request, counting hits so a test can
// prove a cache-clear actually forced a second HTTP round trip.
func gogiosFakeServer(t *testing.T, body string, status int) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// gogiosTestConfig points cfg.GogiosURL at srv and cfg.StateDir at a fresh
// temp dir, the same hermetic setup internal/gogios/gogios_test.go uses.
func gogiosTestConfig(t *testing.T, srv *httptest.Server) config.Config {
	t.Helper()
	cfg := testConfig(t, powertest.NewFakeShelly(t, true))
	cfg.GogiosURL = srv.URL
	cfg.StateDir = t.TempDir()
	cfg.GogiosFetchTimeout = config.Duration(5 * time.Second)
	cfg.GogiosCacheTTL = config.Duration(60 * time.Second)
	return cfg
}

// TestGogiosLocalShowsTheOverview drives runGogios's local path end to end:
// --local is required because gogios routes through the API by default (see
// isGogios), which this test deliberately bypasses to exercise
// gogios.Fetch directly.
func TestGogiosLocalShowsTheOverview(t *testing.T) {
	srv, _ := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
	cfg := gogiosTestConfig(t, srv)

	out, _, err := runCLI(t, cfg, hostsUp(), "--local", "gogios")
	if err != nil {
		t.Fatalf("--local gogios: %v", err)
	}
	if !strings.Contains(out, "GOGIOS Report") {
		t.Errorf("output = %q, want the subject line", out)
	}
	if !strings.Contains(out, "critical=1") {
		t.Errorf("output = %q, want the summary counts", out)
	}
}

// TestGogiosLocalDrillsDownByCategory pins gogios.Report.ChecksFor's full
// split at the local layer, both branches: "critical" goes through the
// severity case (Report.ByStatus), while "stale" and "suppressed" go
// through their own cases (Report.Sections, a lifecycle grouping) -- each
// must list its check by lifecycle/severity, not by a (nonexistent) "STALE"
// or "SUPPRESSED" Status value.
func TestGogiosLocalDrillsDownByCategory(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   string
	}{
		{"critical", "Check Ping6 r1.wg0.wan.buetow.org"},
		{"stale", "Check SWAP blowfish"},
		{"suppressed", "Check Disk fishfinger"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			srv, _ := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
			cfg := gogiosTestConfig(t, srv)

			out, _, err := runCLI(t, cfg, hostsUp(), "--local", "gogios", tc.status)
			if err != nil {
				t.Fatalf("--local gogios %s: %v", tc.status, err)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output = %q, want %q listed", out, tc.want)
			}
		})
	}
}

// TestGogiosLocalCriticalListsAChangedCheckOnce pins the local-path half of
// the statusChanged regression: the CRITICAL in the fixture is listed in both
// statusChanged and unhandled, and "gogios critical" must print it once,
// matching summary.critical=1.
func TestGogiosLocalCriticalListsAChangedCheckOnce(t *testing.T) {
	srv, _ := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
	cfg := gogiosTestConfig(t, srv)

	out, _, err := runCLI(t, cfg, hostsUp(), "--local", "gogios", "critical")
	if err != nil {
		t.Fatalf("--local gogios critical: %v", err)
	}
	if n := strings.Count(out, "Check Ping6 r1.wg0.wan.buetow.org"); n != 1 {
		t.Errorf("output lists the changed CRITICAL %d times, want 1:\n%s", n, out)
	}
}

// TestGogiosLocalSuppressedCriticalIsOnlyUnderSuppressed pins the local
// path's half of the suppressed exclusion: "gogios critical" does not list
// the suppressed CRITICAL (Gogios leaves it out of summary.critical),
// "gogios suppressed" does, and "gogios detail" still finds it.
func TestGogiosLocalSuppressedCriticalIsOnlyUnderSuppressed(t *testing.T) {
	const name = "Check Load r2.wg0.wan.buetow.org"
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"critical"}, false},
		{[]string{"suppressed"}, true},
		{[]string{"detail", name}, true},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			srv, _ := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
			cfg := gogiosTestConfig(t, srv)

			args := append([]string{"--local", "gogios"}, tc.args...)
			out, _, err := runCLI(t, cfg, hostsUp(), args...)
			if err != nil {
				t.Fatalf("%v: %v", args, err)
			}
			if got := strings.Contains(out, name); got != tc.want {
				t.Errorf("%v output lists %q = %v, want %v:\n%s", args, name, got, tc.want, out)
			}
		})
	}
}

// TestGogiosLocalShowsOneChecksDetail pins the "detail <name>" verb,
// including a name containing spaces reconstructed from multiple argv words.
func TestGogiosLocalShowsOneChecksDetail(t *testing.T) {
	srv, _ := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
	cfg := gogiosTestConfig(t, srv)

	out, _, err := runCLI(t, cfg, hostsUp(), "--local", "gogios", "detail", "Check", "Ping6", "r1.wg0.wan.buetow.org")
	if err != nil {
		t.Fatalf("--local gogios detail: %v", err)
	}
	if !strings.Contains(out, "name:   Check Ping6 r1.wg0.wan.buetow.org") || !strings.Contains(out, "status: CRITICAL") {
		t.Errorf("output = %q, want the check's detail", out)
	}
	if !strings.Contains(out, "prev:   OK") {
		t.Errorf("output = %q, want the prevStatus carried over from statusChanged", out)
	}
}

// TestGogiosLocalDetailReportsAnUnknownName is the negative case: a name
// matching no check is an error, not a silent empty render.
func TestGogiosLocalDetailReportsAnUnknownName(t *testing.T) {
	srv, _ := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
	cfg := gogiosTestConfig(t, srv)

	_, _, err := runCLI(t, cfg, hostsUp(), "--local", "gogios", "detail", "no", "such", "check")
	if err == nil || !strings.Contains(err.Error(), "no such Gogios check") {
		t.Errorf("err = %v, want it to say no such check", err)
	}
}

// TestGogiosLocalCacheClearForcesARefetch pins the whole point of the verb:
// a cache well within its TTL must not be served after a clear -- the very
// next read has to hit the network again.
func TestGogiosLocalCacheClearForcesARefetch(t *testing.T) {
	srv, hits := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
	cfg := gogiosTestConfig(t, srv)

	if _, _, err := runCLI(t, cfg, hostsUp(), "--local", "gogios"); err != nil {
		t.Fatalf("priming the cache: %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("hits after priming = %d, want 1", got)
	}

	out, _, err := runCLI(t, cfg, hostsUp(), "--local", "gogios", "cache", "clear")
	if err != nil {
		t.Fatalf("--local gogios cache clear: %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 2 {
		t.Errorf("hits after cache clear = %d, want 2 (a clear must force a re-fetch)", got)
	}
	if !strings.Contains(out, "gogios cache cleared") || !strings.Contains(out, "GOGIOS Report") {
		t.Errorf("output = %q, want the cleared confirmation and the fresh overview", out)
	}
}

// TestGogiosRejectsUnknownVerbLocally mirrors TestMonitoringRejectsTrailingArgs:
// none of these route to the API -- isGogios requires a real verb, the same
// as isMonitoring -- so each reaches runGogios's own validation locally, with
// no --local flag needed.
func TestGogiosRejectsUnknownVerbLocally(t *testing.T) {
	for _, args := range [][]string{
		{"bogus"},
		{"status", "junk"},
		{"critical", "junk"},
		{"cache"},
		{"cache", "junk"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			cfg := testConfig(t, powertest.NewFakeShelly(t, true))

			out, errOut, err := runCLI(t, cfg, hostsUp(), append([]string{"gogios"}, args...)...)
			if err == nil {
				t.Fatalf("gogios %s succeeded; want a usage error", strings.Join(args, " "))
			}
			want := fmt.Sprintf("unknown gogios command %q", strings.Join(args, " "))
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
			if !strings.Contains(errOut, "f3sctl gogios") {
				t.Errorf("stderr = %q, want the usage text", errOut)
			}
			if out != "" {
				t.Errorf("stdout = %q, want nothing: no gogios read may have run", out)
			}
		})
	}
}

// TestGogiosLocalCoversEveryStatus pins the local CLI against gogios.Statuses,
// the list the API's drill-down routes and the remote client also use: every
// category parses as its own verb, routes to the API by default (isGogios),
// and --local prints exactly what gogios.Report.ChecksFor selects for it --
// severities by Status, stale/suppressed by lifecycle section, and an empty
// category as "no <status> checks". The table must cover Statuses exactly.
func TestGogiosLocalCoversEveryStatus(t *testing.T) {
	want := map[string]string{
		"critical": "CRITICAL: Check Ping6 r1.wg0.wan.buetow.org - timed out\n",
		"warning":  "WARNING: Check SWAP blowfish - SWAP WARNING\n",
		"unknown":  "no unknown checks\n", // the only UNKNOWN is suppressed
		"stale":    "WARNING: Check SWAP blowfish - SWAP WARNING\n",
		"suppressed": "UNKNOWN: Check Disk fishfinger - no data\n" +
			"CRITICAL: Check Load r2.wg0.wan.buetow.org - load 42\n",
		"ok": "OK: Check Ping4 master.buetow.org - PING OK\n",
	}
	if len(want) != len(gogios.Statuses()) {
		t.Fatalf("table covers %d categories, gogios.Statuses() has %d", len(want), len(gogios.Statuses()))
	}

	for _, status := range gogios.Statuses() {
		t.Run(status, func(t *testing.T) {
			wantOut, ok := want[status]
			if !ok {
				t.Fatalf("no expectation for gogios.Statuses() category %q", status)
			}
			if sp, ok := parseGogiosArgs([]string{status}); !ok || sp.verb != status {
				t.Errorf("parseGogiosArgs([%s]) = %+v, %v; want verb %q", status, sp, ok, status)
			}
			if !isGogios([]string{"gogios", status}) {
				t.Errorf("isGogios(gogios %s) = false, want true", status)
			}

			srv, _ := gogiosFakeServer(t, gogiosReportJSON, http.StatusOK)
			out, _, err := runCLI(t, gogiosTestConfig(t, srv), hostsUp(), "--local", "gogios", status)
			if err != nil {
				t.Fatalf("--local gogios %s: %v", status, err)
			}
			if out != wantOut {
				t.Errorf("--local gogios %s output = %q, want %q", status, out, wantOut)
			}
		})
	}
}
