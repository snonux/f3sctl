package powerapi

import (
	"testing"

	"github.com/snonux/f3sctl/internal/httpapi/contract"
	"github.com/snonux/f3sctl/internal/inventory"
	"github.com/snonux/f3sctl/internal/power"
)

// fleet builds a snapshot state: f0-f3 up or down, r0-r2 up or down.
func fleet(fUp, k3sUp bool) contract.State {
	var hosts []power.HostStatus
	for _, h := range inventory.Default().ByRole(inventory.RoleF) {
		hosts = append(hosts, power.HostStatus{Name: h.Name, Role: "f", PingKnown: true, Ping: fUp, SSH: fUp})
	}
	for _, h := range inventory.Default().ByRole(inventory.RoleCluster) {
		hosts = append(hosts, power.HostStatus{Name: h.Name, Role: "cluster", PingKnown: true, Ping: k3sUp, SSH: k3sUp})
	}
	return WithSnapshot(contract.State{}, Snapshot{Hosts: hosts})
}

// routeNamed returns the route called name from the surface's table.
func routeNamed(t *testing.T, sf *Surface, name string) contract.Route {
	t.Helper()
	for _, r := range sf.Routes() {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no route %q", name)
	return contract.Route{}
}

// TestHostsOnAndVMsOnAreOfferedInTurn pins the two halves of a wake: hosts-on
// while the hosts are off, vms-on once they are up with the k3s nodes still
// down, and neither once the whole cluster answers.
func TestHostsOnAndVMsOnAreOfferedInTurn(t *testing.T) {
	sf := testNew(inventory.Default())
	hostsOn, vmsOn := routeNamed(t, sf, "hosts-on"), routeNamed(t, sf, "vms-on")
	for _, tc := range []struct {
		name               string
		state              contract.State
		wantHosts, wantVMs bool
	}{
		{"everything off", fleet(false, false), true, false},
		{"hosts up, k3s down", fleet(true, false), false, true},
		{"everything up", fleet(true, true), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hostsOn.Available(tc.state); got != tc.wantHosts {
				t.Errorf("hosts-on available = %v, want %v", got, tc.wantHosts)
			}
			if got := vmsOn.Available(tc.state); got != tc.wantVMs {
				t.Errorf("vms-on available = %v, want %v", got, tc.wantVMs)
			}
		})
	}
	if hostsOn.CLIVerb != "power hosts on" || vmsOn.CLIVerb != "power vms on" {
		t.Errorf("CLI verbs = %q, %q", hostsOn.CLIVerb, vmsOn.CLIVerb)
	}
}
