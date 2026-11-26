// Package cli implements f3sctl's command line: a noun-verb surface over the
// same power.Engine the HTTP API uses.
//
// The spelling is a clean break from the bash predecessor wol-f3s, whose verbs
// had drifted into confusion -- "all" meant "wake f0/f1/f2 but not f3", and
// "shutdown" and "shutdown-all" differed by whether they also stopped the
// Raspberry Pis. Old spellings are rejected outright rather than aliased, so
// muscle memory fails loudly instead of doing something unintended.
package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/snonux/f3sctl/internal"
	"github.com/snonux/f3sctl/internal/config"
	"github.com/snonux/f3sctl/internal/power"
)

const usage = `f3sctl - control the f3s homelab

Usage:
  f3sctl power status          Probe f0-f3 and the k3s nodes
  f3sctl power on              Fans on, wake f0/f1/f2, start r0/r1/r2, un-mute Gogios
  f3sctl power off             Export zusb, mute Gogios, stop guests, power off f0/f1/f2
                               (goes through the API: only pi0/pi1 may shut hosts down;
                               the fans go off too, once f0/f1/f2 are silent -- f3
                               running does not keep them on, the plug does not cool it)
  f3sctl power all on          Fans on, wake f0/f1/f2/f3, start r0/r1/r2, un-mute Gogios
  f3sctl power all off         As "power off", but f3 too: the whole rack dark, then
                               fans off once nothing answers
  f3sctl power all cycle       Cold-cycle f0-f3: "power all off", cut f-host AC once
                               every f-host is dark, restore it, then "power all on"
                               (goes through the API, like every shutdown)
  f3sctl power hosts on        Fans on, wake f0/f1/f2, wait for them; the k3s guests
                               (r0/r1/r2) stay off and Gogios stays muted
  f3sctl power vms on          Start the k3s guests on f0/f1/f2 (already up), wait
                               for r0/r1/r2, un-mute Gogios (goes through the API)
  f3sctl power f0|f1|f2|f3 on  Wake one host only (f0-f2: and start its k3s guest)
  f3sctl power f0|f1|f2|f3 off Power off one host only (fans and Gogios untouched)
  f3sctl fans status           Rack-fan Shelly plug state
  f3sctl fans on               Switch the rack fans on
  f3sctl fans off [--force]    Switch the rack fans off (refuses while f0/f1/f2
                               may still be up, or a power job is running)
  f3sctl ac status             F-host mains AC plug state (shelly2)
  f3sctl ac on                 Restore mains AC to f0-f3 (and their JetKVMs)
  f3sctl ac off [--force]      Cut mains AC to f0-f3 (independent of power off;
                               refuses while any f-host may still be up, or a
                               power job is running)
  f3sctl monitoring status     Is Gogios alerting muted?
  f3sctl monitoring mute       Suppress Gogios alerting
  f3sctl monitoring unmute     Resume Gogios alerting (clears a stranded mute)
  f3sctl gogios [status]       Gogios alert report overview
  f3sctl gogios critical|warning|unknown|stale|suppressed|ok
                               List that category's checks
  f3sctl gogios detail <name>  One check's full detail (name may contain spaces)
  f3sctl gogios cache clear    Force the next read to re-fetch the report
  f3sctl version               Print the version

Global flags:
  --remote, -r   Drive the command through the HTTP API on pi0/pi1 instead of
                 acting locally. Needs api_url and an API key (config, or
                 F3SCTL_URL / F3SCTL_KEY). A Wake-on-LAN magic packet is not
                 routed, so a wake from a host with no interface on the lab
                 LAN (10.20.0.0/24) uses the API by itself when api_url and
                 a key are configured, and is refused when they are not.
  --local, -l    Act on the homelab directly instead of calling the API. Only
                 works where an authorised SSH key exists, i.e. on pi0/pi1:
                 the key is pinned to those two hosts. Use for debugging or
                 when running on a Pi. A wake under --local is refused, with
                 no packet sent, from a host with no interface on the lab LAN.
  --force, -f    Confirm an action the server guards, e.g. switching the rack
                 fans or f-host AC off while hosts are still running or a
                 power job is in flight.
  --verbose, -v  Trace every API call to stderr: method, URL, status, which of
                 pi0/pi1 answered, and how long it took. Implies --remote,
                 since there is nothing to trace when acting locally.

f3sctl powers only the FreeBSD bhyve hosts f0-f3. It never powers a Raspberry
Pi: pi0 and pi1 are where it runs, and powering them off would remove the only
way to power anything back on.
`

// Run executes one CLI invocation.
//
// ctx is what an operator's Ctrl-C, a SIGTERM or a dropped session's SIGHUP
// cancels (main binds it to all three). Cancelling it does not abandon the
// work mid-step: every wait honours it, and the steps that must still happen
// -- restoring f-host AC after an interrupted `power all cycle` -- run on a
// context detached from it.
func Run(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer) error {
	return run(ctx, cfg, args, stdout, stderr, nil, false, runSeams{})
}

// RunLocal executes an invocation that must act on the homelab directly,
// never through the API.
//
// This is what the API's own detached child uses. It has to bypass the routing
// in globalFlags.useAPI: a shutdown started by the API which then called the
// API would simply recurse. ctx is as for Run: a SIGTERM to that child cancels
// it rather than killing the process outright.
func RunLocal(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer,
	reporter power.Reporter) error {

	return run(ctx, cfg, args, stdout, stderr, reporter, true, runSeams{})
}

// runSeams are the probes run consults that tests replace. The zero value is
// production: each nil field means the real mechanism.
type runSeams struct {
	// liveHosts is what the fans/AC off guard consults; nil means the plug's
	// real ICMP-and-SSH probe on the engine runPlug builds.
	liveHosts liveHostsFunc
	// interfaceAddrs lists the local interface addresses a default-routed
	// wake checks against the inventory broadcast; nil means
	// net.InterfaceAddrs. See routeOffLANWake.
	interfaceAddrs interfaceAddrsFunc
}

// run executes one invocation.
//
// seams are the probes tests substitute (see runSeams); both exported entry
// points pass the zero value, the real mechanisms.
func run(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer,
	reporter power.Reporter, forceLocal bool, seams runSeams) error {

	args, flags := parseGlobalFlags(args)
	if forceLocal {
		flags.local = true
	}

	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}

	// Shutdowns go through the API by default, from anywhere: only pi0/pi1
	// hold a key the f-hosts will accept, so this is the difference between
	// the same command working everywhere and failing on a laptop. See
	// globalFlags.useAPI.
	if args[0] != "version" && args[0] != "help" && flags.useAPI(args) {
		return runRemote(ctx, cfg, args, flags, stdout, stderr)
	}

	// A wake stays local by default, but a magic packet only works from the
	// lab LAN: from anywhere else it goes through the API, or is refused,
	// instead of reporting success for a packet nobody received. Under
	// --local it is refused outright off the lab LAN. The API's own job child
	// (RunLocal) runs on a Pi with --local: it passes the same interface
	// check, since the Pis are on the lab LAN, and never takes the API detour.
	if isWake(args) {
		handled, err := routeOffLANWake(ctx, cfg, args, flags, seams.interfaceAddrs, stdout, stderr)
		if handled || err != nil {
			return err
		}
		// On the lab LAN, a wake that starts the k3s guests still needs the
		// key pinned to pi0/pi1; without it here, it goes through the API.
		if handled, err := routeGuestStart(ctx, cfg, args, flags, stdout, stderr); handled {
			return err
		}
	}

	return dispatchLocal(ctx, cfg, args, flags, stdout, stderr, reporter, seams)
}

// dispatchLocal runs a command that run has decided to perform here rather
// than through the API.
func dispatchLocal(ctx context.Context, cfg config.Config, args []string, flags globalFlags,
	stdout, stderr io.Writer, reporter power.Reporter, seams runSeams) error {

	switch args[0] {
	case "version":
		fmt.Fprintf(stdout, "f3sctl %s\n", internal.Version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	case "power":
		return runPower(ctx, cfg, args[1:], flags.local, stdout, stderr, reporter)
	case "fans":
		return runPlug(ctx, cfg, fansPlug, args[1:], flags.force, seams.liveHosts, stdout, stderr)
	case "ac":
		return runPlug(ctx, cfg, acPlug, args[1:], flags.force, seams.liveHosts, stdout, stderr)
	case "monitoring":
		return runMonitoring(ctx, cfg, args[1:], stdout, stderr)
	case "gogios":
		return runGogios(ctx, cfg, args[1:], stdout, stderr)
	}

	if hint := retiredVerbHint(args[0]); hint != "" {
		fmt.Fprintf(stderr, "%s\n\n", hint)
	}
	fmt.Fprint(stderr, usage)
	return fmt.Errorf("unknown command %q", args[0])
}

// runPower performs a power command locally. local is --local (or RunLocal):
// it keeps the Gogios mute on the SSH verb even without a readable key,
// rather than letting gatewaySwitchFor route it through the API.
func runPower(ctx context.Context, cfg config.Config, args []string, local bool,
	stdout, stderr io.Writer, reporter power.Reporter) error {

	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}

	// Resolve before building an Engine or touching the SSH identity: what was
	// asked for is decided from the arguments alone, and a spelling nobody
	// accepts must cost nothing and change nothing.
	act, err := powerActionFor(args)
	if err != nil {
		fmt.Fprint(stderr, usage)
		return err
	}

	// A local shutdown needs a key the f-hosts will accept, and that key is
	// pinned to pi0/pi1. Say so up front rather than letting it surface as an
	// unreadable-file error part way through the sequence, after the NFS and
	// zusb checks have already run.
	if isShutdown(append([]string{"power"}, args...)) {
		if _, idErr := cfg.ResolveSSHIdentity(); idErr != nil {
			return fmt.Errorf("cannot shut hosts down from here: %w.\n"+
				"The f3sctl key is pinned to pi0/pi1, so only they may do this. "+
				"Drop --local to go through the API instead", idErr)
		}
	}
	// Starting the k3s guests runs vm-start over SSH with that same key, so
	// a wake that starts them refuses here, before any fan or packet, rather
	// than waking the hosts and then retrying a doomed SSH for twenty
	// minutes. `power hosts on` needs no key: it is the way to wake from here.
	if startsGuests(cfg, append([]string{"power"}, args...)) {
		if _, idErr := cfg.ResolveSSHIdentity(); idErr != nil {
			return fmt.Errorf("cannot start the k3s guests from here: %w.\n"+
				"The f3sctl key is pinned to pi0/pi1. Drop --local to go through the API, "+
				"or run `f3sctl power hosts on` to wake the hosts without their guests", idErr)
		}
	}

	eng, err := power.New(cfg)
	if err != nil {
		return err
	}
	eng.WithReporter(reporter)
	// The wake's closing un-mute needs the key pinned to pi0/pi1. Every power
	// command that mutes or un-mutes now also needs that key for its own SSH
	// (shutdowns, and the k3s guest start above), so by here a key is
	// readable and this keeps the SSH verb; the API route it can pick is a
	// leftover from when a keyless wake ran locally (see gatewaySwitchFor).
	eng.WithGatewaySwitch(gatewaySwitchFor(cfg, local))
	return act(ctx, eng, stdout)
}

// powerEngine is the subset of *power.Engine methods a powerAction may call.
//
// It exists as a test seam, not for production flexibility: Off, OffAll and
// OffHost dial real SSH connections on a genuine *power.Engine, so pinning
// which method powerActionFor bound to a given spelling (see
// TestPowerActionForBindsTheRightMethod in cli_test.go) needs a fake standing
// in for the engine rather than driving real SSH. *power.Engine already has
// every method below with a matching signature, so it satisfies this
// interface without any change on its side.
type powerEngine interface {
	On(ctx context.Context, log io.Writer) error
	Off(ctx context.Context, log io.Writer) error
	OnAll(ctx context.Context, log io.Writer) error
	OffAll(ctx context.Context, log io.Writer) error
	CycleAll(ctx context.Context, log io.Writer) error
	OnHostsOnly(ctx context.Context, log io.Writer) error
	StartVMs(ctx context.Context, log io.Writer) error
	OnHost(ctx context.Context, log io.Writer, name string) error
	OffHost(ctx context.Context, log io.Writer, name string) error
	ProbeAll(ctx context.Context) []power.HostStatus
	FansStatus(ctx context.Context) (power.FansState, error)
	ACStatus(ctx context.Context) (power.ACState, error)
}

// powerAction is one resolved power operation, ready to run against a
// powerEngine. printStatus has exactly this shape, so the read-only verb
// needs no adapter.
type powerAction func(ctx context.Context, eng powerEngine, out io.Writer) error

// rackOp adapts a whole-rack powerEngine method (On, Off, OnAll, OffAll) to a
// powerAction. Passing a method expression on the powerEngine interface (e.g.
// powerEngine.On) keeps the table in powerActionForSpelling to one line per
// accepted spelling.
func rackOp(op func(powerEngine, context.Context, io.Writer) error) powerAction {
	return func(ctx context.Context, eng powerEngine, out io.Writer) error {
		return op(eng, ctx, out)
	}
}

// hostOp adapts a single-host powerEngine method (OnHost, OffHost) to a
// powerAction, binding the host name the command named.
func hostOp(op func(powerEngine, context.Context, io.Writer, string) error, name string) powerAction {
	return func(ctx context.Context, eng powerEngine, out io.Writer) error {
		return op(eng, ctx, out, name)
	}
}

// powerSpelling is the parsed shape of a `power` argument list: which verb it
// names and, for a per-host or per-group command, which target.
//
// It exists so the remote-routing decision (isShutdown, in remote.go) and the
// local dispatch (powerActionFor, below) are both built from one parse of the
// arguments rather than two independent ones that could disagree. They used
// to disagree: isShutdown checked only that a 3-token command ended in "off",
// ignoring the middle word entirely, so malformed spellings like
// `power on off` and `power status off` were classified as legitimate
// shutdowns and routed straight to the API, never reaching powerActionFor's
// validation at all.
type powerSpelling struct {
	verb   string // "status", "on", "off", or "cycle" (only with target "all")
	target string // "" (whole rack), "all", targetHosts, targetVMs, or a host name
}

// targetHosts and targetVMs are the group words of `power hosts on` (wake
// f0/f1/f2, leave their k3s guests off) and `power vms on` (start those
// guests). Both are reserved host names (inventory.reservedHostNames).
const (
	targetHosts = "hosts"
	targetVMs   = "vms"
)

// parsePowerArgs parses a `power` argument list -- args with the leading
// "power" token already stripped -- into the one spelling it names. ok is
// false for anything not documented: wrong arity, trailing junk, or a verb
// where a host name belongs (`power off on`, `power status on`).
func parsePowerArgs(args []string) (sp powerSpelling, ok bool) {
	switch len(args) {
	case 1:
		if isPowerVerb(args[0]) {
			return powerSpelling{verb: args[0]}, true
		}

	case 2:
		switch {
		// "all" is a group, not a host name, so it is matched before the
		// per-host spellings below.
		case args[0] == "all" && (args[1] == "on" || args[1] == "off" || args[1] == "cycle"):
			return powerSpelling{verb: args[1], target: "all"}, true
		// "hosts" and "vms" are the two halves of a wake, k3s guests apart
		// (power.Engine.OnHostsOnly and StartVMs). On only: shutting the
		// guests down without their hosts is not a thing this tool does.
		case (args[0] == targetHosts || args[0] == targetVMs) && args[1] == "on":
			return powerSpelling{verb: "on", target: args[0]}, true
		case isPowerVerb(args[0]):
			// A verb where a host name belongs: `power off on`, `power status
			// on`. Deliberately matched and rejected here, rather than falling
			// into the per-host case below, so it is reported as the malformed
			// spelling it is rather than as `unknown host "off"`.
		case args[1] == "on" || args[1] == "off":
			return powerSpelling{verb: args[1], target: args[0]}, true
		}
	}

	return powerSpelling{}, false
}

// isPowerVerb reports whether w names an operation rather than a host.
func isPowerVerb(w string) bool {
	return w == "on" || w == "off" || w == "status"
}

// powerActionFor resolves a `power` argument list to the one operation it
// names, or reports that it names none.
//
// Arity is part of every match via parsePowerArgs, and that is the whole
// reason this exists rather than a switch on args[0]: dispatching on the
// first word alone made `power on f3` run the CLUSTER-WIDE wake and silently
// drop "f3" on the floor, and `power off f2` power the whole cluster off. The
// documented per-host spelling is `power f3 on`, so writing the words the
// other way round is an easy mistake to make -- and it was answered by doing
// something far larger than asked, with no warning. A near-miss is a usage
// error here, never a cluster-wide action.
//
// Trailing junk is rejected for the same reason: `power status f0` asks for
// something this tool does not do (printStatus always probes the whole
// inventory), so it must say so rather than quietly print the full table.
func powerActionFor(args []string) (powerAction, error) {
	sp, ok := parsePowerArgs(args)
	if !ok {
		return nil, fmt.Errorf("unknown power command %q", strings.Join(args, " "))
	}
	return powerActionForSpelling(sp), nil
}

// powerActionForSpelling maps an already-validated powerSpelling onto the
// Engine method it names. Split out of powerActionFor so that function stays
// about parsing+validating and this one about the on/off, rack/group/host
// method table.
func powerActionForSpelling(sp powerSpelling) powerAction {
	switch {
	case sp.target == "" && sp.verb == "status":
		return printStatus
	case sp.target == "" && sp.verb == "on":
		return rackOp(powerEngine.On)
	case sp.target == "" && sp.verb == "off":
		return rackOp(powerEngine.Off)
	case sp.target == "all" && sp.verb == "on":
		return rackOp(powerEngine.OnAll)
	case sp.target == "all" && sp.verb == "off":
		return rackOp(powerEngine.OffAll)
	case sp.target == "all" && sp.verb == "cycle":
		return rackOp(powerEngine.CycleAll)
	case sp.target == targetHosts:
		return rackOp(powerEngine.OnHostsOnly)
	case sp.target == targetVMs:
		return rackOp(powerEngine.StartVMs)
	case sp.verb == "on":
		return hostOp(powerEngine.OnHost, sp.target)
	default: // sp.verb == "off"
		return hostOp(powerEngine.OffHost, sp.target)
	}
}

// retiredVerbHint maps a wol-f3s spelling to its replacement, so the clean
// break is a signpost rather than a dead end.
func retiredVerbHint(v string) string {
	switch v {
	case "all":
		return "`all` was wol-f3s. Use: f3sctl power on"
	case "shutdown", "poweroff", "down":
		return "`shutdown` was wol-f3s. Use: f3sctl power off"
	case "shutdown-f3", "poweroff-f3", "down-f3":
		return "`shutdown-f3` was wol-f3s. Use: f3sctl power f3 off"
	case "f0", "f1", "f2", "f3":
		return fmt.Sprintf("wol-f3s took a bare host name. Use: f3sctl power %s on", v)
	case "shutdown-pis", "shutdown-all":
		return "f3sctl does not power the Raspberry Pis. Shut them down by hand if you need to."
	}
	return ""
}

// errUsage signals that usage has already been printed.
var errUsage = fmt.Errorf("no command given")
