package power

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.buetow.org/f3sctl/internal/inventory"
)

func TestOnWithoutClusterNodes(t *testing.T) {
	rack := inventory.Host{Name: "rack", Role: inventory.RoleF, Storage: inventory.StorageMaster}
	gate := inventory.Host{Name: "gate", Role: inventory.RoleGateway}

	t.Run("silent host", func(t *testing.T) {
		eng, pw := vmTestEngine(t)
		eng.cfg.Inventory.Hosts = []inventory.Host{rack}

		var log bytes.Buffer
		err := eng.On(t.Context(), &log)
		if err == nil || !strings.Contains(err.Error(), "rack") {
			t.Fatalf("On returned %v with %v starts, want a failure naming rack", err, vmStarts(pw))
		}
		if strings.Contains(log.String(), "All k3s nodes answer") {
			t.Errorf("claimed readiness with no cluster probes:\n%s", log.String())
		}
	})

	t.Run("successful starts", func(t *testing.T) {
		eng, pw := vmTestEngine(t, "rack", "peer")
		eng.cfg.Inventory.Hosts = []inventory.Host{
			rack,
			{Name: "peer", Role: inventory.RoleF},
			{Name: "other", Role: inventory.RoleF, Standalone: true},
		}

		var log bytes.Buffer
		if err := eng.OnAll(t.Context(), &log); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(vmStarts(pw), ","); got != "peer,rack" {
			t.Errorf("vm-start sent to %q, want peer,rack", got)
		}
		if strings.Contains(log.String(), "All k3s nodes answer") {
			t.Errorf("claimed readiness with no cluster probes:\n%s", log.String())
		}
	})

	t.Run("failed start still unmutes on timeout", func(t *testing.T) {
		eng, pw := vmTestEngine(t, rack.Name)
		eng.cfg.Inventory.Hosts = []inventory.Host{rack, gate}
		pw.agentVerbErr = map[string]error{rack.Name: errors.New("vm start failed")}
		err := eng.On(t.Context(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), rack.Name) {
			t.Fatalf("On returned %v, want the failed host named", err)
		}
		if len(vmStarts(pw)) < 2 || !slices.Contains(pw.verbCalls(), "gogios-unmute:gate") {
			t.Errorf("agent calls = %v, want retries and an unmute", pw.verbCalls())
		}
	})

	t.Run("cancelled wait", func(t *testing.T) {
		eng, pw := vmTestEngine(t)
		eng.cfg.Inventory.Hosts = []inventory.Host{rack, gate}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(10*time.Millisecond, cancel)
		if err := eng.On(ctx, io.Discard); !errors.Is(err, context.Canceled) {
			t.Fatalf("On returned %v, want context.Canceled", err)
		}
		if got := pw.verbCalls(); len(got) != 0 {
			t.Errorf("agent calls = %v, want no start or unmute", got)
		}
	})
}

func TestOnAcceptsAnsweringNodesWithoutStartAcknowledgements(t *testing.T) {
	nodes := inventory.Default().ByRole(inventory.RoleCluster)
	eng, pw := vmTestEngine(t, hostNames(nodes)...)
	gateways := eng.cfg.Inventory.ByRole(inventory.RoleGateway)
	if len(nodes) == 0 || len(gateways) == 0 {
		t.Fatal("default inventory must include cluster nodes and gateways")
	}

	var probed sync.Map
	eng.isUp = func(_ context.Context, ip string) (bool, bool) {
		probed.Store(ip, true)
		return false, true // Only SSH answers.
	}
	if err := eng.On(t.Context(), io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if _, ok := probed.Load(node.IP); !ok {
			t.Errorf("no probe for cluster node %s", node.Name)
		}
	}
	calls := pw.verbCalls()
	for _, gateway := range gateways {
		if !slices.Contains(calls, "gogios-unmute:"+gateway.Name) {
			t.Errorf("agent calls = %v, want unmute on %s", calls, gateway.Name)
		}
	}
	if got := vmStarts(pw); len(got) > 0 {
		t.Errorf("vm-start sent to %v despite silent hosts", got)
	}
}
