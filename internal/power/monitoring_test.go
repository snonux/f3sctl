package power

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/snonux/f3sctl/internal/config"
	"github.com/snonux/f3sctl/internal/gogios"
	"github.com/snonux/f3sctl/internal/inventory"
)

// The Gogios mute mechanism (gateways, the cluster wait, the un-mute-anyway
// rule) is pinned in internal/gogios's monitor tests. These fakes let the
// Engine's tests pin only what Engine owns: when it mutes or un-mutes, and how
// it words each outcome the mechanism can report.

// fakeMonitor is the gogiosMonitor stand-in. It records each call ("mute",
// "unmute", "unmute-gogios") and returns scripted outcomes.
type fakeMonitor struct {
	mu    sync.Mutex
	calls []string

	// unmuteGogios, if set, scripts UnmuteGogios; nil means every node
	// answered and every gateway un-muted.
	unmuteGogios func(ctx context.Context, log io.Writer, rewake func()) error
}

func (f *fakeMonitor) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeMonitor) callsList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeMonitor) Mute(context.Context, io.Writer) error {
	f.record("mute")
	return nil
}

func (f *fakeMonitor) Unmute(context.Context, io.Writer) error {
	f.record("unmute")
	return nil
}

func (f *fakeMonitor) UnmuteGogios(ctx context.Context, log io.Writer, rewake func()) error {
	f.record("unmute-gogios")
	if f.unmuteGogios == nil {
		return nil
	}
	return f.unmuteGogios(ctx, log, rewake)
}

func (f *fakeMonitor) Status(context.Context) []gogios.GatewayMute {
	f.record("status")
	return nil
}

// clusterNeverAnswered is the error gogios.Monitor.UnmuteGogios returns when
// the budget ran out with down still unreachable (it un-muted anyway).
func clusterNeverAnswered(down ...string) error {
	return fmt.Errorf("%w after 1m0s: %s", gogios.ErrClusterIncomplete, strings.Join(down, ", "))
}

// abandonOnCancel scripts UnmuteGogios for a wait that never ends on its own:
// it returns what gogios.Monitor returns when the wait is cancelled, with the
// marker left untouched.
func abandonOnCancel(ctx context.Context, _ io.Writer, _ func()) error {
	<-ctx.Done()
	return fmt.Errorf("%w: %w", gogios.ErrWaitAbandoned, ctx.Err())
}

// gatewayAndNode is a config with one gateway and one k3s node, and an
// un-mute budget that has already run out, so UnmuteGogios answers at once.
func gatewayAndNode() config.Config {
	cfg := config.Default()
	cfg.Inventory.Hosts = []inventory.Host{
		{Name: "blowfish", Role: inventory.RoleGateway, IP: "192.0.2.1"},
		{Name: "r0", Role: inventory.RoleCluster, IP: "192.0.2.10"},
	}
	cfg.UnmuteTimeout = config.Duration(-time.Second)
	return cfg
}

// New wires a real gogios.Monitor that waits on the Engine's own probing
// (downNodes over Probe): with r0 silent, the wake's un-mute reports it.
func TestNewWiresTheMonitorToTheEnginesProbe(t *testing.T) {
	e, err := New(gatewayAndNode())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e.isUp = func(_ context.Context, ip string) (up, known bool) { return ip != "192.0.2.10", true }
	e.probe = noSSH{}
	// A fake transport keeps the un-mute off real SSH; the monitor is rebuilt
	// over it exactly as New builds one, so the probe wiring is New's own.
	pw := &fakePower{}
	e.power = pw
	e.monitor = e.newMonitor()

	err = e.UnmuteGogios(context.Background(), io.Discard, nil)
	if !errors.Is(err, gogios.ErrClusterIncomplete) || !strings.HasSuffix(err.Error(), ": r0") {
		t.Fatalf("UnmuteGogios err = %v, want ErrClusterIncomplete naming r0", err)
	}
	if got := pw.verbCalls(); len(got) != 1 || got[0] != "gogios-unmute:blowfish" {
		t.Errorf("verb calls = %v, want the un-mute anyway", got)
	}
}

// TestEngineDelegatesMonitoringToTheMonitor pins the thin surface: each of
// Engine's monitoring methods reaches the monitor exactly once.
func TestEngineDelegatesMonitoringToTheMonitor(t *testing.T) {
	mon := &fakeMonitor{}
	e := &Engine{monitor: mon}
	ctx := context.Background()

	_ = e.MuteGogios(ctx, io.Discard)
	_ = e.UnmuteNow(ctx, io.Discard)
	_ = e.UnmuteGogios(ctx, io.Discard, nil)
	_ = e.MonitoringStatus(ctx)

	want := "mute,unmute,unmute-gogios,status"
	if got := strings.Join(mon.callsList(), ","); got != want {
		t.Errorf("monitor calls = %s, want %s", got, want)
	}
}

// TestEngineDownNodesListsTheHostsThatDidNotAnswer pins the adapter the real
// monitor waits on: Engine.Probe's failed pings, by name.
func TestEngineDownNodesListsTheHostsThatDidNotAnswer(t *testing.T) {
	hosts := []inventory.Host{{Name: "r0", IP: "192.0.2.10"}, {Name: "r1", IP: "192.0.2.11"}}
	e := &Engine{
		isUp:  func(_ context.Context, ip string) (up, known bool) { return ip == "192.0.2.11", true },
		probe: noSSH{},
	}

	if got := e.downNodes(context.Background(), hosts); len(got) != 1 || got[0] != "r0" {
		t.Errorf("downNodes = %v, want [r0]", got)
	}
}

// noSSH is a ProbeBackend whose SSH probe never answers and never dials.
type noSSH struct{}

func (noSSH) Ping(context.Context, string) (up, known bool) { return false, true }
func (noSSH) SSH(context.Context, inventory.Host) bool      { return false }
