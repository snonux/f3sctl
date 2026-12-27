package agent

import (
	"fmt"
	"strings"
)

// k3sGuest is the vm-bhyve guest this verb starts: r0 on f0 and r1 on f1 are
// each named "rocky" on their own host. On f3 "rocky" is an unrelated VM, and
// the k3s guest is called "r2" and autostarts (Host.GuestAutostart), so the
// engine never sends this verb there (power.Engine.startsVMs).
const k3sGuest = "rocky"

// runVMStart starts this host's k3s guest unless it is already running.
//
// It exists because the k3s hosts no longer autostart their guest:
// vm_list is empty in their rc.conf, so a host boots with r0/r1/r2 left off,
// and f3sctl decides whether to start them. A plain wake (`power on`) sends
// this verb once the host answers; `power hosts on` deliberately does not,
// for the cluster-up-without-Kubernetes case, and `power vms on` sends it
// later.
//
// Idempotent on purpose. The engine re-sends it until it succeeds, a host
// that still has the guest in vm_list may already have started it, and
// `vm start` on a running guest fails. So "already running" is checked first
// and counts as success rather than as an error a caller would have to
// recognise in vm-bhyve's wording.
func runVMStart() error {
	out, err := runCommand("vm", "list")
	if err != nil {
		return fmt.Errorf("vm list: %w: %s", err, trimmed(out))
	}
	if guestRunning(string(out), k3sGuest) {
		fmt.Printf("%s is already running\n", k3sGuest)
		return nil
	}

	out, err = runCommand("vm", "start", k3sGuest)
	fmt.Print(string(out))
	if err != nil {
		return fmt.Errorf("vm start %s: %w", k3sGuest, err)
	}
	fmt.Printf("%s started\n", k3sGuest)
	return nil
}

// guestRunning reports whether `vm list` output shows name in the Running
// state. vm-bhyve prints one row per guest, name first and state last, e.g.
//
//	NAME   DATASTORE  LOADER  CPU  MEMORY  VNC  AUTO  STATE
//	rocky  default    uefi    4    14G     -    No    Running (1234)
//
// Matching the first field exactly keeps a guest called "rocky-test" from
// counting as "rocky".
func guestRunning(list, name string) bool {
	for _, line := range strings.Split(list, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != name {
			continue
		}
		return strings.Contains(line, "Running")
	}
	return false
}
