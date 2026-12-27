package power

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"git.buetow.org/f3sctl/internal/inventory"
)

// This file is the k3s-guest half of a wake. The k3s hosts f0/f1 no longer
// autostart their bhyve guest (r0/r1): their rc.conf has an empty vm_list,
// so f3sctl decides whether the guests start. Three spellings make that
// choice:
//
//   - `power on`, `power all on`, `power fN on` (and the cycle's wake): wake
//     the host, then start its guest once its sshd answers -- the cluster
//     comes back exactly as it did when vm-bhyve autostarted it;
//   - `power hosts on`: wake f0/f1/f3 and wait for them, start nothing, leave
//     Gogios muted -- the cluster up without Kubernetes;
//   - `power vms on`: start the guests on hosts that are already up, then
//     wait for r0/r1/r2 and un-mute Gogios -- the second half of the above.
//
// Two hosts never get vm-start (k3sHostsIn): f2 is not a k3s host any more
// (removed on 2026-12-25 due to a hardware defect), and
// f3 autostarts its guest r2 (inventory.Host.GuestAutostart), so r2 also comes
// up on a `power hosts on`.

// vmStartVerb is the agent verb that starts a host's k3s guest. Idempotent on
// the agent side (agent.runVMStart), which is what lets the poll below re-send
// it until it succeeds.
const vmStartVerb = "vm-start"

// vmPollInterval is the default gap between untilHostsUp's rounds: how often a
// host still booting is dialled again, and a failed vm-start retried.
//
// A host takes a minute or two from magic packet to sshd, so a few seconds
// costs nothing in latency and keeps the dial count low.
const vmPollInterval = 5 * time.Second

// hostRewakeInterval is how often a wait for f-hosts re-sends their magic
// packets while any is still silent. Same value and reason as the Gogios
// wait's own rewakeInterval (internal/gogios): a NIC can ignore the first
// packet, as f1's did on 2026-09-25.
const hostRewakeInterval = 2 * time.Minute

// k3sHostsIn returns the hosts of a wake whose guest f3sctl starts: the
// members of the power group that do not autostart it (f0/f1), in the order
// given. Everything else is dropped, so `power all on` starts no guest on f2
// or f3.
func (e *Engine) k3sHostsIn(hosts []inventory.Host) []inventory.Host {
	starts := map[string]bool{}
	for _, h := range e.cfg.Inventory.GuestStartHosts() {
		starts[h.Name] = true
	}
	var out []inventory.Host
	for _, h := range hosts {
		if starts[h.Name] {
			out = append(out, h)
		}
	}
	return out
}

// vmPoll returns the gap between untilHostsUp's rounds: the field when a test
// set one, else vmPollInterval.
func (e *Engine) vmPoll() time.Duration {
	if e.vmPollEvery > 0 {
		return e.vmPollEvery
	}
	return vmPollInterval
}

// hostRewake returns how often untilHostsUp re-sends magic packets: the field
// when a test set one, else hostRewakeInterval.
func (e *Engine) hostRewake() time.Duration {
	if e.hostRewakeEvery > 0 {
		return e.hostRewakeEvery
	}
	return hostRewakeInterval
}

// startVM is the per-host action of a guest start: send vm-start and log
// what the agent said.
func (e *Engine) startVM(ctx context.Context, log io.Writer, h inventory.Host) error {
	out, err := e.powerBackend().AgentVerb(ctx, h, vmStartVerb)
	if out != "" {
		fmt.Fprintf(log, "  %s: %s\n", h.Name, out)
	}
	return err
}

// untilHostsUp polls hosts until each one's sshd answers and, when act is not
// nil, act has succeeded on it. It returns the names still pending when ctx
// ends; nil means every host got there.
//
// sshd, not ping: the guest start runs over SSH, and an sshd that answers is
// the "finished booting" signal the rest of the package uses too.
//
// A failed act is retried next round rather than giving up: the first
// vm-start can race the host's own boot (vmm.ko not loaded yet, the zpool
// still importing), and the caller bounds the whole wait with ctx. It is
// logged only when a host's error changes, so a host that fails the same way
// for the whole budget (a missing doas rule, say) costs one log line, not one
// every vmPollInterval.
//
// When rewake is not nil, it is called every hostRewake while any host is
// still silent. Hosts that answer but whose act failed do not trigger it:
// they are clearly awake.
func (e *Engine) untilHostsUp(ctx context.Context, log io.Writer, hosts []inventory.Host,
	act func(context.Context, io.Writer, inventory.Host) error, rewake func([]inventory.Host)) []string {

	pending := append([]inventory.Host(nil), hosts...)
	lastRewake := time.Now()
	logged := map[string]string{}
	for {
		var silent []inventory.Host
		pending, silent = e.hostsUpRound(ctx, log, pending, act, logged)
		if len(pending) == 0 {
			return nil
		}
		if rewake != nil && len(silent) > 0 && time.Since(lastRewake) >= e.hostRewake() {
			rewake(silent)
			lastRewake = time.Now()
		}
		if err := sleepCtx(ctx, e.vmPoll()); err != nil {
			return hostNames(pending)
		}
	}
}

// hostsUpRound is one round of untilHostsUp: it returns the hosts still
// pending after it, and which of those did not answer at all. logged holds
// the last act error logged per host, so a repeat is not logged again.
func (e *Engine) hostsUpRound(ctx context.Context, log io.Writer, hosts []inventory.Host,
	act func(context.Context, io.Writer, inventory.Host) error,
	logged map[string]string) (pending, silent []inventory.Host) {

	for _, h := range hosts {
		if ctx.Err() != nil {
			pending = append(pending, h)
			continue
		}
		if !e.probeBackend().SSH(ctx, h) {
			pending = append(pending, h)
			silent = append(silent, h)
			continue
		}
		if act != nil {
			if err := act(ctx, log, h); err != nil {
				if ctx.Err() == nil && logged[h.Name] != err.Error() {
					fmt.Fprintf(log, "  ! %s: %v; retrying\n", h.Name, err)
					logged[h.Name] = err.Error()
				}
				pending = append(pending, h)
				continue
			}
		}
		e.reporter().HostState(h.Name, HostDone, upDetail(act))
	}
	return pending, silent
}

// upDetail is the job host-map entry for a host untilHostsUp is done with.
func upDetail(act func(context.Context, io.Writer, inventory.Host) error) string {
	if act == nil {
		return "answering SSH"
	}
	return "k3s guest started"
}

// guestStarter starts the k3s guests of a wake in the background, alongside
// the Gogios wait: the guests can only come up once their host has booted,
// and r0/r1/r2 are what that wait is waiting for, so running the two
// concurrently keeps the wake's total budget the unmute_timeout it always
// was.
type guestStarter struct {
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	pending []string
}

// startGuests launches the background guest start for hosts (already filtered
// to f0/f1). log must be safe for concurrent use; on() passes a
// serialized writer.
func (e *Engine) startGuests(ctx context.Context, log io.Writer, hosts []inventory.Host) *guestStarter {
	gctx, cancel := context.WithCancel(ctx)
	g := &guestStarter{cancel: cancel}
	if len(hosts) == 0 {
		return g
	}
	fmt.Fprintf(log, "Starting the k3s guests on %s as each host answers SSH...\n",
		strings.Join(hostNames(hosts), ", "))
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		g.pending = e.untilHostsUp(gctx, log, hosts, e.startVM, nil)
	}()
	return g
}

// stop ends the background start and returns the hosts whose guest it never
// started.
func (g *guestStarter) stop() []string {
	g.cancel()
	g.wg.Wait()
	return g.pending
}

// reportUnstartedGuests logs the hosts whose guest a wake never started, and
// how to finish the job. Logged rather than folded into the wake's error: the
// wake already fails naming the r-nodes that never answered, and this is the
// reason why, which belongs next to the per-host lines above it.
func reportUnstartedGuests(log io.Writer, pending []string) {
	if len(pending) == 0 {
		return
	}
	fmt.Fprintf(log, "  The k3s guest was never started on %s. Once the host is up, run "+
		"`f3sctl power vms on`.\n", strings.Join(pending, ", "))
}

// OnHostsOnly wakes f0/f1/f3 without starting r0 and r1: the cluster hosts up,
// Kubernetes down (r2 autostarts on f3, but one node of three has no quorum). Fans on, magic packets, then a wait (bounded by
// unmute_timeout, re-sending packets to silent hosts) until every host's sshd
// answers.
//
// Gogios is left as it is -- muted, after the shutdown that took the hosts
// down. Un-muting would page for r0/r1, which are down on purpose. `power
// vms on` starts the guests and un-mutes once they answer.
func (e *Engine) OnHostsOnly(ctx context.Context, log io.Writer) error {
	hosts := e.cfg.Inventory.PowerGroup()
	if err := e.wakeHosts(ctx, log, hosts); err != nil {
		return err
	}

	e.reporter().Step("waiting for the hosts to answer SSH")
	fmt.Fprintln(log, "Waiting for the hosts to answer SSH; the k3s guests stay off...")
	wctx, cancel := context.WithTimeout(ctx, e.cfg.UnmuteTimeout.D())
	defer cancel()
	rewake := func(silent []inventory.Host) { e.rewake(log, silent) }
	if pending := e.untilHostsUp(wctx, log, hosts, nil, rewake); len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wake interrupted before %s answered: %w", strings.Join(pending, ", "), err)
		}
		return fmt.Errorf("wake incomplete: %s did not answer SSH within %s",
			strings.Join(pending, ", "), e.cfg.UnmuteTimeout.D())
	}

	fmt.Fprintln(log, "All hosts answer. The k3s guests are off and Gogios stays muted; "+
		"start them with `f3sctl power vms on`.")
	return nil
}

// StartVMs starts the k3s guests on f0/f1; f3 must be up too. It then
// waits for r0/r1/r2 and un-mutes Gogios -- the second half of `power hosts
// on`.
//
// It refuses before starting anything when a host does not answer SSH: its
// guest cannot be started, and un-muting would then page for a node that is
// down because its host is. `power on` is the command for hosts that are off.
func (e *Engine) StartVMs(ctx context.Context, log io.Writer) error {
	hosts := e.cfg.Inventory.PowerGroup()
	if silent := e.silentHosts(ctx, hosts); len(silent) > 0 {
		return fmt.Errorf("refusing to start the k3s guests: %s not answering SSH; "+
			"wake the hosts with `f3sctl power on` instead", strings.Join(silent, ", "))
	}

	// Every host above has to be up, because every node is waited for below,
	// but a host that autostarts its guest needs no vm-start.
	hosts = e.k3sHostsIn(hosts)
	e.reporter().Step("starting the k3s guests")
	fmt.Fprintf(log, "Starting the k3s guests on %s...\n", strings.Join(hostNames(hosts), ", "))
	var failed []string
	for _, h := range hosts {
		if err := e.startVM(ctx, log, h); err != nil {
			e.reporter().HostState(h.Name, HostFailed, err.Error())
			failed = append(failed, fmt.Sprintf("%s: %v", h.Name, err))
			continue
		}
		e.reporter().HostState(h.Name, HostDone, "k3s guest started")
	}
	if len(failed) > 0 {
		// Gogios stays muted: the guests that did start are not worth a page
		// storm for the ones that did not, and the error says what to retry.
		return fmt.Errorf("could not start every k3s guest (Gogios left muted): %s",
			strings.Join(failed, "; "))
	}

	e.reporter().Step("waiting for the k3s nodes, then un-muting Gogios")
	if err := e.UnmuteGogios(ctx, log, nil); err != nil {
		return wakeUnmuteError(ctx, err)
	}
	fmt.Fprintln(log, "All k3s nodes answer; Gogios monitoring is un-muted.")
	return nil
}

// silentHosts returns the names of hosts whose sshd does not answer.
func (e *Engine) silentHosts(ctx context.Context, hosts []inventory.Host) []string {
	var out []string
	for _, h := range hosts {
		if !e.probeBackend().SSH(ctx, h) {
			out = append(out, h.Name)
		}
	}
	return out
}

// startHostGuest is OnHost's guest half for a k3s host: wait (bounded by
// unmute_timeout, re-sending the packet while it is silent) until the host
// answers SSH, then start its guest. Gogios is not touched, as before: a
// single-host wake never managed the mute.
func (e *Engine) startHostGuest(ctx context.Context, log io.Writer, h inventory.Host) error {
	fmt.Fprintf(log, "Waiting for %s to answer SSH, then starting its k3s guest...\n", h.Name)
	wctx, cancel := context.WithTimeout(ctx, e.cfg.UnmuteTimeout.D())
	defer cancel()
	rewake := func(silent []inventory.Host) { e.rewake(log, silent) }
	if pending := e.untilHostsUp(wctx, log, []inventory.Host{h}, e.startVM, rewake); len(pending) > 0 {
		err := ctx.Err()
		if err == nil {
			err = errors.New("timed out")
		}
		return fmt.Errorf("%s: magic packet sent, but its k3s guest was not started (%w); "+
			"once it is up, run `f3sctl power vms on`", h.Name, err)
	}
	return nil
}
