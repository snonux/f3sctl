package power

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"git.buetow.org/f3sctl/internal/inventory"
)

// ProbeAll returns the status of every host worth reporting: the f-hosts that
// can be powered, and the k3s nodes that indicate whether the cluster is
// actually usable.
//
// The gateways are excluded: they are infrastructure f3sctl talks *through*,
// they are not part of what it powers, and if they were down this call could
// not have been served in the first place.
func (e *Engine) ProbeAll(ctx context.Context) []HostStatus {
	var hosts []inventory.Host
	hosts = append(hosts, e.cfg.Inventory.ByRole(inventory.RoleF)...)
	hosts = append(hosts, e.cfg.Inventory.ByRole(inventory.RoleCluster)...)
	return e.Probe(ctx, hosts)
}

// LiveHosts returns the names of the power-group hosts (f0/f1/f3) that may
// still be drawing power, in inventory order. f2 is never in this list: the
// fan plug does not cool it. See RackActivity.
//
// "May still be" rather than "are": a host whose liveness could not be
// determined is included, because this feeds a cooling guard and an
// unprobeable host is not a host that is known to be off. See RackActivity.
//
// ICMP or SSH, either one: this answers "is anything drawing power in that
// rack", which is what the fan guards need to know. A host mid-boot has no
// sshd yet but answers ICMP and is very much running and generating heat; a
// host whose ICMP is filtered from here still answers sshd.
//
// This is the CLI's view of the guard (cli.plugOff, for the fans). It is one
// of three; see RackActivity for the rule they share and for what separates
// them.
func (e *Engine) LiveHosts(ctx context.Context) []string {
	return e.RackActivity(ctx).Hosts()
}

// RackActivity is what the fan guards decide on: which of the power-group
// hosts (f0/f1/f3) may still be drawing power, and why they might be.
//
// f2 is deliberately not part of this: it was removed from the cluster
// (hardware defect, 2026-12-25), is out of the rack, and the Shelly plug does not cool it, so f2's liveness has no bearing on whether
// switching the plug off is safe. This is the same fact inventory.PowerGroup
// already encodes for the wake/shutdown pair; RackActivity applies it to the
// fan guard too. Before this, a bare `power off` (which never touches f2)
// would leave the fans on for good whenever f2 happened to be running for its
// own reasons -- correct if the plug cooled f2, which it does not.
//
// There are three guards, and this type is the single rule behind all of them:
//
//   - `f3sctl fans off` refuses while the rack is busy (cli.plugOff, via
//     Engine.LiveHosts),
//   - the last step of a rack-wide shutdown leaves the plug alone while the
//     rack is busy (Engine.fansOffOnceTheRackIsIdle),
//   - and the HTTP API both advertises its `force` field and enforces it on
//     POST /fans/off (httpapi, via RackActivityFrom and Engine.RackActivity).
//
// They used to be three separate readings of "is anything up", and the third
// one disagreed: it read HostStatus.Ping, which had already thrown away whether
// the probe ran at all, so `f3sctl fans off` and `f3sctl fans off --remote`
// gave opposite answers in exactly the environment the whole guard was written
// for. Sharing the rule is what stops that recurring; the comment that used to
// assert they could not disagree did not.
//
// What still differs is the *evidence*, not the rule. Engine.RackActivity
// probes on demand and wants confirmedDownProbes consecutive silences per host;
// RackActivityFrom folds an already-taken snapshot, one probe per host. The API
// advertises from the cheap one and enforces with the strict one, so it can
// only ever be more cautious than a client expects, never less.
type RackActivity struct {
	// running is every host that may still be drawing power, in inventory
	// order. It is the union of up and unknown; kept separately because the
	// order is what the operator sees and the two sub-lists are not
	// interleaved in it.
	running []string
	// up answered ICMP: known to be running.
	up []string
	// unknown could not be probed at all -- no ping(8), a probe that could not
	// be started, a cancelled context. Counted as running, because the guard
	// has no evidence that they are not, and a probe that cannot run must not
	// read as a cold rack.
	unknown []string
	// unconfigured is set when the guard's group had no hosts at all (see
	// unconfiguredActivity). running then holds a single placeholder, so
	// every reader of Hosts() -- not just of Busy() -- sees a busy rack.
	unconfigured bool
}

// unconfiguredRack is the placeholder a guard over an empty group reports as
// still running.
const unconfiguredRack = "the rack (no hosts configured)"

// unconfiguredActivity is what a guard reports when its group is empty.
//
// An empty group means the inventory has nothing to judge, not that the rack
// is cold, so it fails safe: busy, with a reason that says why. A guard that
// read "no hosts" as "nothing running" would hand the fans or the mains plug
// to whatever misconfiguration emptied the group.
func unconfiguredActivity() RackActivity {
	return RackActivity{running: []string{unconfiguredRack}, unconfigured: true}
}

// Busy reports whether anything in the rack may still be drawing power, and so
// whether the fans must stay on.
func (a RackActivity) Busy() bool { return len(a.running) > 0 }

// Hosts names those hosts, in inventory order.
func (a RackActivity) Hosts() []string { return a.running }

// add records one host's probed liveness. Down contributes nothing: the whole
// type is a list of reasons to leave the cooling alone.
func (a *RackActivity) add(name string, l hostLiveness) {
	switch l {
	case livenessUp:
		a.up = append(a.up, name)
		a.running = append(a.running, name)
	case livenessUnknown:
		a.unknown = append(a.unknown, name)
		a.running = append(a.running, name)
	}
}

// RackActivityFrom applies the same rule to probe results that have already
// been gathered, rather than probing again.
//
// This is what the HTTP API judges its per-request snapshot with. It exists
// because that snapshot (Engine.ProbeAll) is taken once for the whole response
// and every availability predicate is judged against that one instant -- and
// because re-probing per request would make a watchface poll wait out the
// confirmation gaps. The evidence is therefore weaker than Engine.RackActivity
// gives, one probe per host; the rule applied to it is identical, including
// that an unprobeable host counts as running.
//
// Only the inventory's power group is judged (PowerGroupStatuses): the plug
// cools f0/f1/f3, and neither the k3s guests nor the standalone f2 are in that
// set. See RackActivity's doc comment for why f2 is excluded even though it is
// Role f. The group is the same one Engine.RackActivity probes, so the two
// halves of the guard cannot drift apart over which hosts count.
func RackActivityFrom(inv inventory.Inventory, statuses []HostStatus) RackActivity {
	return snapshotActivity(inv.PowerGroup(), statuses)
}

// ACActivityFrom is RackActivityFrom for the f-host AC plug: every f-host
// counts (EveryFHostStatuses, f2 included), because shelly2 cuts mains to the
// whole set.
func ACActivityFrom(inv inventory.Inventory, statuses []HostStatus) RackActivity {
	return snapshotActivity(inv.EveryFHost(), statuses)
}

// snapshotActivity folds the statuses of group's hosts, in snapshot order. An
// empty group fails safe (unconfiguredActivity), exactly as the probing half
// does in Engine.activityOf.
func snapshotActivity(group []inventory.Host, statuses []HostStatus) RackActivity {
	if len(group) == 0 {
		return unconfiguredActivity()
	}
	var a RackActivity
	for _, st := range statusesIn(group, statuses) {
		a.add(st.Name, livenessOf(st))
	}
	return a
}

// PowerGroupStatuses returns the statuses of the hosts in inv.PowerGroup --
// the hosts a bare `power on|off` (Engine.On/Off) acts on -- in snapshot
// order.
//
// This and EveryFHostStatuses are how a snapshot is judged against the set an
// operation would touch: the fan guard here and the API's availability
// predicates both select through them rather than restating which hosts
// belong to which group.
func PowerGroupStatuses(inv inventory.Inventory, statuses []HostStatus) []HostStatus {
	return statusesIn(inv.PowerGroup(), statuses)
}

// EveryFHostStatuses returns the statuses of the hosts in inv.EveryFHost --
// the hosts `power all on|off` (Engine.OnAll/OffAll) acts on -- in snapshot
// order.
func EveryFHostStatuses(inv inventory.Inventory, statuses []HostStatus) []HostStatus {
	return statusesIn(inv.EveryFHost(), statuses)
}

// K3sNodeStatuses returns the statuses of the k3s nodes (r0/r1/r2, the
// cluster role) -- what `power vms on` starts and the wake waits for -- in
// snapshot order.
func K3sNodeStatuses(inv inventory.Inventory, statuses []HostStatus) []HostStatus {
	return statusesIn(inv.ByRole(inventory.RoleCluster), statuses)
}

// statusesIn keeps the statuses whose host is in group. A status for a host
// the group does not contain -- whatever its Role -- is dropped.
func statusesIn(group []inventory.Host, statuses []HostStatus) []HostStatus {
	var out []HostStatus
	for _, st := range statuses {
		if slices.ContainsFunc(group, func(h inventory.Host) bool { return h.Name == st.Name }) {
			out = append(out, st)
		}
	}
	return out
}

// Why explains what is keeping the fans on, distinguishing hosts that answered
// from hosts nothing could be learned about. The difference matters to whoever
// reads it: the first is the rack working as intended, the second means this
// machine cannot probe the rack and every other liveness answer it gives is
// equally worthless.
func (a RackActivity) Why() string {
	if a.unconfigured {
		return "the inventory configures no hosts for this guard, so the rack is assumed running"
	}
	var parts []string
	if len(a.up) > 0 {
		parts = append(parts, strings.Join(a.up, ", ")+" still running")
	}
	if len(a.unknown) > 0 {
		parts = append(parts, strings.Join(a.unknown, ", ")+
			" could not be probed, so assumed running")
	}
	return strings.Join(parts, "; ")
}

// RackActivity probes the power group (f0/f1/f3) and reports which of them
// may still be drawing power. This is the strict half of the guard: each host
// that stays silent is probed confirmedDownProbes times before it counts as
// off.
//
// f2 is not probed here: the plug does not cool it, so its liveness cannot
// change the answer. See RackActivity's doc comment.
//
// Each host is probed with ICMP and an sshd dial together (Engine.answers),
// so a host whose ICMP is filtered but whose sshd answers counts as running.
// The two run concurrently, so a host that is off costs one ProbeTimeout per
// round, not two.
//
// Concurrently, because a host that is off costs several ProbeTimeouts (see
// confirmLiveness) and the caller is usually a person waiting at a terminal or
// a shutdown holding the rack in an undefined state.
func (e *Engine) RackActivity(ctx context.Context) RackActivity {
	return e.activityOf(ctx, e.cfg.Inventory.PowerGroup())
}

// ACActivity probes every f-host (f0–f3) and reports which may still be
// drawing power. This is the strict half of the AC-off guard: shelly2 cuts
// mains to the whole set, so f2 counts here even though RackActivity
// excludes it for the fan plug.
func (e *Engine) ACActivity(ctx context.Context) RackActivity {
	return e.activityOf(ctx, e.cfg.Inventory.EveryFHost())
}

// activityOf is the shared probe loop behind RackActivity and ACActivity:
// confirmed consecutive silences per host, in parallel, folded into a
// RackActivity. An empty group fails safe (unconfiguredActivity).
func (e *Engine) activityOf(ctx context.Context, hosts []inventory.Host) RackActivity {
	if len(hosts) == 0 {
		return unconfiguredActivity()
	}
	state := make([]hostLiveness, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func(i int, h inventory.Host) {
			defer wg.Done()
			state[i] = e.confirmLiveness(ctx, h)
		}(i, h)
	}
	wg.Wait()

	var a RackActivity
	for i, h := range hosts {
		a.add(h.Name, state[i])
	}
	return a
}

// hostLiveness is one host's probed state, with "could not tell" kept apart
// from "silent" -- the distinction the fan guards turn on.
type hostLiveness int

const (
	livenessDown hostLiveness = iota
	livenessUp
	livenessUnknown
)

// confirmLiveness probes one host until it has an answer worth acting on.
//
// Up or unknown ends it immediately; down only counts after
// confirmedDownProbes consecutive silences, the same evidence awaitPowerDown
// demands before it records a host as safely powered off. It has to be at
// least that strict, because it decides the more dangerous question. One
// missed ping is not proof of a power-down -- the interface goes DOWN and back
// UP again during a normal shutdown, which is exactly the moment this runs (see
// awaitPowerDown for the observed f0/f1 logs) -- and on a single probe one
// dropped echo reply would have been enough to cut cooling to a running host.
//
// The cost is real: an idle rack takes confirmedDownProbes probes per host,
// spaced by probeGap, before `fans off` or a shutdown's last step will accept
// that it is idle. The hosts are probed in parallel and a busy rack answers on
// the first round, so what this actually slows down is switching the fans off
// -- the one operation worth being sure about.
//
// Each probe is Engine.answers, ICMP and sshd together: a host whose sshd
// answers is up even with its ICMP filtered, so the guard never reads a
// running host as cold just because ping cannot reach it from here.
func (e *Engine) confirmLiveness(ctx context.Context, h inventory.Host) hostLiveness {
	for misses := 0; ; {
		up, known := e.answers(ctx, h)
		switch {
		case up:
			return livenessUp
		case !known:
			return livenessUnknown
		}

		if misses++; misses >= confirmedDownProbes {
			return livenessDown
		}

		select {
		case <-ctx.Done():
			// Cancelled mid-way: fewer misses than required, so nothing has
			// been established. Say so rather than rounding down to "off".
			return livenessUnknown
		case <-time.After(e.probeGap()):
		}
	}
}
