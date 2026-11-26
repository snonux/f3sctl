package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/snonux/f3sctl/internal/config"
	"github.com/snonux/f3sctl/internal/powertest"
)

// TestStartsGuestsClassifiesEveryWake pins which commands start a k3s guest
// over SSH and so need the key pinned to pi0/pi1: every wake of f0-f2 and
// `power vms on`, but not `power hosts on`, `power f3 on` or anything else.
func TestStartsGuestsClassifiesEveryWake(t *testing.T) {
	cfg := powerConfig(t, powertest.NewFakeShelly(t, false)) // f0 (power group) and f3
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"power", "on"}, true},
		{[]string{"power", "all", "on"}, true},
		{[]string{"power", "f0", "on"}, true},
		{[]string{"power", "vms", "on"}, true},
		{[]string{"power", "hosts", "on"}, false},
		{[]string{"power", "f3", "on"}, false},
		{[]string{"power", "off"}, false},
		{[]string{"power", "status"}, false},
		{[]string{"power", "vms", "off"}, false},
		{[]string{"fans", "on"}, false},
	} {
		if got := startsGuests(cfg, tc.args); got != tc.want {
			t.Errorf("startsGuests(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// TestVMStartRoutesThroughTheAPI: `power vms on` goes through the API by
// default, like a shutdown, and is not a wake (it sends no magic packet).
func TestVMStartRoutesThroughTheAPI(t *testing.T) {
	args := []string{"power", "vms", "on"}
	if !(globalFlags{}).useAPI(args) {
		t.Error("useAPI(power vms on) = false, want the API by default")
	}
	if (globalFlags{local: true}).useAPI(args) {
		t.Error("useAPI(power vms on) under --local = true, want local")
	}
	if isWake(args) {
		t.Error("isWake(power vms on) = true, want false: it sends no packet")
	}
	if !isWake([]string{"power", "hosts", "on"}) {
		t.Error("isWake(power hosts on) = false, want true: it sends the packets")
	}
}

// TestPowerHostsOnNeedsNoKey: the hosts-only wake starts no guest, so it
// runs locally on the lab LAN without an SSH key and without the API -- the
// way to wake the rack from earth when the API is down.
func TestPowerHostsOnNeedsNoKey(t *testing.T) {
	srv, hits := countingAPI(t)
	shelly := powertest.NewFakeShelly(t, false)
	cfg := powerConfig(t, shelly)
	lab := labConfig(t, srv.URL, "secret")
	cfg.APIURL, cfg.APIKeyFile = lab.APIURL, lab.APIKeyFile
	// powerConfig's f0 sits on an unrouted address, so its sshd never
	// answers; a short budget ends the wait soon after the fans and packets
	// this test is about, as an incomplete wake naming f0.
	cfg.UnmuteTimeout = config.Duration(50 * time.Millisecond)

	var out, errBuf bytes.Buffer
	err := run(context.Background(), cfg, []string{"power", "hosts", "on"}, &out, &errBuf, nil, false,
		runSeams{liveHosts: hostsUp().hosts, interfaceAddrs: onLANOf(cfg.Inventory.Broadcast)})
	if err == nil || !strings.Contains(err.Error(), "f0") {
		t.Errorf("err = %v, want the wait for f0 to run out", err)
	}
	if hits.Load() != 0 {
		t.Errorf("API hits = %d, want none", hits.Load())
	}
	if !strings.Contains(out.String(), "magic packet to f0") {
		t.Errorf("stdout = %q, want f0 woken locally", out.String())
	}
	if got := shelly.SetCalls(); len(got) != 1 || !got[0] {
		t.Errorf("Switch.Set calls = %v, want the fans switched on", got)
	}
}

// TestGuestStartRefusalNamesTheFittingWayOut: --local is told to drop it,
// a run with no API is told to configure one, and `power vms on` is never
// pointed at `power hosts on`, which cannot start a guest.
func TestGuestStartRefusalNamesTheFittingWayOut(t *testing.T) {
	idErr := errors.New("no readable SSH identity")
	for _, tc := range []struct {
		name           string
		local, vmStart bool
		want, notWant  []string
	}{
		{"--local wake", true, false, []string{"Drop --local", "power hosts on"}, []string{"Configure the API"}},
		{"wake with no API", false, false, []string{"Configure the API", "power hosts on"}, []string{"Drop --local"}},
		{"--local vms on", true, true, []string{"Drop --local"}, []string{"power hosts on"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := guestStartRefusal(idErr, tc.local, tc.vmStart).Error()
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("%q does not mention %q", msg, w)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(msg, w) {
					t.Errorf("%q mentions %q", msg, w)
				}
			}
		})
	}
}

// TestKeylessWakeWithoutAnAPIIsRefusedLocally: no key and no API, so the
// wake cannot be routed anywhere; it is refused before the fans or a packet.
func TestKeylessWakeWithoutAnAPIIsRefusedLocally(t *testing.T) {
	t.Setenv("F3SCTL_URL", "")
	t.Setenv("F3SCTL_KEY", "")
	shelly := powertest.NewFakeShelly(t, false)
	cfg := powerConfig(t, shelly)
	cfg.SSHIdentity = configWithIdentity(t, false).SSHIdentity
	cfg.APIURL = ""

	var out, errBuf bytes.Buffer
	err := run(context.Background(), cfg, []string{"power", "on"}, &out, &errBuf, nil, false,
		runSeams{liveHosts: hostsUp().hosts, interfaceAddrs: onLANOf(cfg.Inventory.Broadcast)})
	if err == nil || !strings.Contains(err.Error(), "Configure the API") {
		t.Fatalf("err = %v, want the keyless refusal naming the API", err)
	}
	if got := shelly.SetCalls(); len(got) != 0 {
		t.Errorf("Switch.Set calls = %v, want none", got)
	}
}
