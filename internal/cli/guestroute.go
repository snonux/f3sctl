package cli

import (
	"context"
	"fmt"
	"io"

	"git.buetow.org/f3sctl/internal/config"
)

// The k3s hosts f0/f1 boot with their guest (r0/r1) off, and f3sctl
// starts it with the agent's vm-start verb, over SSH, with the key that is
// pinned to pi0/pi1 (see power/vms.go). This file decides where a command
// that starts a guest runs, by the same reasoning as shutdowns (isShutdown):
// only a host holding that key can do it.

// isVMStart reports whether args name `power vms on`. It routes through the
// API by default, from anywhere (globalFlags.useAPI), like a shutdown: it
// needs the pinned key, and like every long job it belongs where the API's
// job lock can see it.
func isVMStart(args []string) bool {
	if len(args) == 0 || args[0] != "power" {
		return false
	}
	sp, ok := parsePowerArgs(args[1:])
	return ok && sp.verb == "on" && sp.target == targetVMs
}

// startsGuests reports whether args name a command that starts a k3s guest
// over SSH: `power vms on`, and every wake of a k3s host -- `power on`,
// `power all on` (all are woken, but only f0/f1 get a guest started), `power
// fN on` for one of those two. `power hosts on` and `power f2|f3 on` start no
// guest and need no key: r2 autostarts on f3 (inventory.GuestStartHosts).
func startsGuests(cfg config.Config, args []string) bool {
	if len(args) == 0 || args[0] != "power" {
		return false
	}
	sp, ok := parsePowerArgs(args[1:])
	if !ok || sp.verb != "on" {
		return false
	}
	switch sp.target {
	case "", "all", targetVMs:
		return true
	case targetHosts:
		return false
	}
	for _, h := range cfg.Inventory.GuestStartHosts() {
		if h.Name == sp.target {
			return true
		}
	}
	return false
}

// routeGuestStart sends a wake that starts k3s guests through the API when
// this machine has no readable f3sctl SSH key but has an API to use, and
// reports handled=true. Otherwise -- the key is here, --local was given, or
// there is no API -- it leaves the command to the local path (handled=false),
// where runPower refuses a keyless guest start before anything is switched.
//
// Up to now a wake from earth on the lab LAN stayed local; it needed no key,
// only a broadcast. Starting the guests changes that, and going through the
// API is what keeps `f3sctl power on` working there unchanged.
func routeGuestStart(ctx context.Context, cfg config.Config, args []string, flags globalFlags,
	stdout, stderr io.Writer) (handled bool, err error) {

	if flags.local || !startsGuests(cfg, args) {
		return false, nil
	}
	if _, idErr := cfg.ResolveSSHIdentity(); idErr == nil {
		return false, nil
	}
	if _, keyErr := cfg.ResolveAPIKey(); keyErr != nil || cfg.ResolveAPIURL() == "" {
		return false, nil
	}
	fmt.Fprintln(stderr, "f3sctl: no f3sctl SSH key here to start the k3s guests with; "+
		"waking through the API")
	if err := runRemote(ctx, cfg, args, flags, stdout, stderr); err != nil {
		// Before the guests stopped autostarting, this wake ran locally and
		// needed no API; say how to still wake the rack while it is down.
		return true, fmt.Errorf("%w (if the API is unreachable, `f3sctl power hosts on` "+
			"wakes the hosts from here without their k3s guests)", err)
	}
	return true, nil
}

// guestStartRefusal is runPower's error for a guest start with no readable
// f3sctl SSH key. It names the way out that fits how the command got here:
// under --local, dropping it; otherwise (no API configured, so
// routeGuestStart left it local) configuring the API. A wake also gets
// `power hosts on`, which needs no key; `power vms on` does not, since waking
// the hosts without their guests is no way to start the guests.
func guestStartRefusal(idErr error, local, vmStart bool) error {
	way := "Configure the API (api_url or F3SCTL_URL, and a key in F3SCTL_KEY or api_key_file) to go through it"
	if local {
		way = "Drop --local to go through the API"
	}
	if !vmStart {
		way += ", or run `f3sctl power hosts on` to wake the hosts without their guests"
	}
	return fmt.Errorf("cannot start the k3s guests from here: %w.\n"+
		"The f3sctl key is pinned to pi0/pi1. %s", idErr, way)
}
