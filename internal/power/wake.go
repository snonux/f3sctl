package power

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"git.buetow.org/f3sctl/internal/gogios"
	"git.buetow.org/f3sctl/internal/inventory"
)

// On wakes the k3s bhyve hosts f0/f1/f3 and starts the guests of f0 and f1
// (r2 autostarts on f3).
//
// Order matters: the fans go on before the hosts, not after, so the rack is
// never under load without cooling. If the plug cannot be switched, nothing is
// woken at all — running the cluster with no fans is worse than leaving it
// off.
func (e *Engine) On(ctx context.Context, log io.Writer) error {
	return e.on(ctx, log, e.cfg.Inventory.PowerGroup())
}

// on is the shared wake sequence: fans first, then magic packets, then start
// the k3s guests as their hosts boot, wait for the cluster and clear the
// Gogios mute.
func (e *Engine) on(ctx context.Context, log io.Writer, hosts []inventory.Host) error {
	if err := e.wakeHosts(ctx, log, hosts); err != nil {
		return err
	}

	guestHosts := e.k3sHostsIn(hosts)
	if len(guestHosts) > 0 && len(e.cfg.Inventory.ByRole(inventory.RoleCluster)) == 0 {
		return e.wakeWithoutNodes(ctx, log, guestHosts)
	}

	// The k3s hosts boot with their guest off (vms.go), so the wake starts
	// it once each host answers SSH. That runs alongside the Gogios wait
	// below, which is waiting for exactly those guests; the log is shared by
	// both goroutines, hence serialized.
	log = serialized(log)
	guests := e.startGuests(ctx, log, guestHosts)

	e.reporter().Step("waiting for the k3s nodes, then un-muting Gogios")

	// While it waits for the cluster, UnmuteGogios re-sends the magic packets
	// (rewake), since a host can ignore the first one. On timeout it un-mutes
	// anyway, so a host that never came back alerts instead of hiding behind
	// the mute, and names the missing nodes. That is the wake's error: the
	// packets went out, but the cluster did not come back, and a job that
	// says "done" would contradict the page. A gateway that could not be
	// un-muted after a complete wake is reported too -- a mute left on one
	// gateway is a monitoring gap -- but worded as what it is.
	rewake := func() {
		e.reporter().Step("re-sending Wake-on-LAN packets to hosts still down")
		e.rewake(log, hosts)
		e.reporter().Step("waiting for the k3s nodes, then un-muting Gogios")
	}
	err := e.UnmuteGogios(ctx, log, rewake)
	// Once every k3s node answers, their guests are running whatever the
	// starter last saw (it may not have heard back from its last vm-start
	// yet), so its leftovers only matter when the wait failed.
	if pending := guests.stop(); err != nil {
		reportUnstartedGuests(log, pending)
	}
	if err != nil {
		return wakeUnmuteError(ctx, err)
	}

	fmt.Fprintln(log, "All k3s nodes answer; Gogios monitoring is un-muted.")
	return nil
}

// Without cluster probes the monitor would return before the guest starts
// finish. Wait for vm-start itself, keeping the usual wake budget and the
// policy of un-muting on timeout but leaving the marker on cancellation.
func (e *Engine) wakeWithoutNodes(ctx context.Context, log io.Writer, hosts []inventory.Host) error {
	e.reporter().Step("waiting for the hosts to start their k3s guests")
	fmt.Fprintln(log, "No k3s nodes configured. Waiting for the hosts to start their guests...")
	wctx, cancel := context.WithTimeout(ctx, e.cfg.UnmuteTimeout.D())
	defer cancel()
	rewake := func(silent []inventory.Host) { e.rewake(log, silent) }
	pending := e.untilHostsUp(wctx, log, hosts, e.startVM, rewake)
	reportUnstartedGuests(log, pending)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wake interrupted before un-muting Gogios. Once the guests are up, run "+
			"`f3sctl monitoring unmute`: %w", err)
	}

	e.reporter().Step("un-muting Gogios")
	err := e.UnmuteNow(ctx, log)
	if len(pending) > 0 {
		incomplete := fmt.Errorf("wake incomplete: k3s guests not started on %s within %s",
			strings.Join(pending, ", "), e.cfg.UnmuteTimeout.D())
		if err != nil {
			return fmt.Errorf("%w; %w", incomplete, err)
		}
		return incomplete
	}
	if err != nil {
		return wakeUnmuteError(ctx, err)
	}
	fmt.Fprintln(log, "All requested k3s guests started. Gogios monitoring is un-muted.")
	return nil
}

// wakeHosts is the first half of every wake: the fans on, then one magic
// packet per host. It returns before waiting for anything.
func (e *Engine) wakeHosts(ctx context.Context, log io.Writer, hosts []inventory.Host) error {
	e.logWarnings(log)

	e.reporter().Step("switching the rack fans on")
	fmt.Fprintln(log, "Switching the rack fans on...")
	if _, err := e.fansBackend().Set(ctx, true); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Interrupted, not refused: the plug was never judged.
			return fmt.Errorf("wake interrupted before any host was woken; Gogios may still "+
				"be muted from the shutdown. Re-run `f3sctl power on` (or `power all on`): %w", ctxErr)
		}
		return fmt.Errorf("refusing to wake hosts with the fans off: %w", err)
	}

	e.reporter().Step("sending Wake-on-LAN packets")
	for _, h := range hosts {
		fmt.Fprintf(log, "Sending a magic packet to %s (%s)...\n", h.Name, h.MAC)
		if err := e.powerBackend().Wake(h); err != nil {
			e.reporter().HostState(h.Name, HostFailed, err.Error())
			return err
		}
		e.reporter().HostState(h.Name, HostDone, "magic packet sent")
	}
	return nil
}

// wakeUnmuteError words on()'s UnmuteGogios failure by what actually
// happened, most specific first:
//
//   - the wait was abandoned (gogios.ErrWaitAbandoned): the marker is untouched and
//     not every node was seen; "woke, but" would claim a wake nobody saw
//     finish;
//   - cancelled during the un-mute itself, after the wait ended: some
//     gateways may be un-muted, some not, and the cluster may or may not be
//     complete -- gogios.ErrClusterIncomplete stays in the chain when it applies;
//   - the cluster never came back (gogios.ErrClusterIncomplete);
//   - every node answered but a gateway could not be un-muted.
func wakeUnmuteError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, gogios.ErrWaitAbandoned):
		return fmt.Errorf("wake interrupted before every k3s node answered; Gogios left "+
			"muted, clear it with `f3sctl monitoring unmute` once the nodes are up: %w", err)
	case ctx.Err() != nil:
		if !errors.Is(err, ctx.Err()) {
			err = fmt.Errorf("%w: %w", err, ctx.Err())
		}
		return fmt.Errorf("wake interrupted while un-muting Gogios; check `f3sctl monitoring "+
			"status` and clear what is left with `f3sctl monitoring unmute`: %w", err)
	case errors.Is(err, gogios.ErrClusterIncomplete):
		return fmt.Errorf("wake incomplete: %w", err)
	}
	return fmt.Errorf("woke, but Gogios is not fully un-muted: %w", err)
}

// rewake re-sends a magic packet to every host of a wake. Hosts already up
// ignore it, so there is no need to work out which ones are still down.
// Failures are logged, not returned: this is a retry of a step that already
// succeeded once, and the caller keeps waiting either way. A successful
// re-send refreshes the host's "done" entry in the job's host map.
func (e *Engine) rewake(log io.Writer, hosts []inventory.Host) {
	for _, h := range hosts {
		if err := e.powerBackend().Wake(h); err != nil {
			// Logged only: the host's first packet already went out, and
			// marking it failed would leave a failed host in a job that ends
			// done once the cluster answers.
			fmt.Fprintf(log, "  ! re-sending the magic packet to %s: %v\n", h.Name, err)
			continue
		}
		e.reporter().HostState(h.Name, HostDone, "magic packet re-sent")
	}
}

// OnAll wakes every f-host, f2 included.
func (e *Engine) OnAll(ctx context.Context, log io.Writer) error {
	return e.on(ctx, log, e.cfg.Inventory.EveryFHost())
}

// OnHost wakes a single named host, without touching the fans or the Gogios
// marker. For f0 and f1 it then waits for the host to boot and
// starts its k3s guest, since those hosts no longer autostart it (vms.go);
// for f2 and f3 (which autostarts r2) the wake is the packet alone.
func (e *Engine) OnHost(ctx context.Context, log io.Writer, name string) error {
	h, err := e.powerHost(name)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "Sending a magic packet to %s (%s)...\n", h.Name, h.MAC)
	if err := e.powerBackend().Wake(h); err != nil {
		return err
	}
	if len(e.k3sHostsIn([]inventory.Host{h})) == 0 {
		return nil
	}
	return e.startHostGuest(ctx, log, h)
}
