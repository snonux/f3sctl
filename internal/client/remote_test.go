package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"git.buetow.org/f3sctl/internal/config"
)

// fakeAPI is a minimal stand-in for the httpapi server, wired just well enough
// to drive the client's --remote path end to end over real HTTP: GET /
// (root, with links to "power", "ac-control" and "status"), GET /power (the
// power section folder), GET /ac-control (linking to "fans"), GET /fans (advertising the fans-off action with its force
// checkbox), POST /fans/off (the action itself), and GET /status (so
// runAction's post-action showStatus has somewhere to land).
//
// This is deliberately not a copy of httpapi's own Siren rendering -- it only
// has to satisfy the wire contract client.Entity decodes, the same contract
// docs/CLIENT.md documents and internal/httpapi/powerapi/handlers_test.go exercises
// from the server side. Keeping the two independent is the point: a test
// built by importing httpapi's renderer could pass by construction even if
// the two packages had quietly drifted apart on the wire format.
type fakeAPI struct {
	srv     *httptest.Server
	wantKey string

	// coldSnapshot, when true, reproduces the gz0 disagreement: handleFans
	// omits the "force" checkbox from the fans-off advertisement, as
	// powerapi's rackBusy (the cheap single-probe snapshot) does when it reads the rack
	// as idle, while handleFansOff still 409s without force=true, as
	// powerapi's stricter, re-probing rackStillBusy() does when it
	// disagrees and finds a host up within the same request. When false (the
	// zero value, used by every test predating gz0), the field is always
	// advertised and never enforced without being offered first.
	coldSnapshot bool

	// hangPost makes POST /fans/off hold the request until the client gives
	// up on it -- an action still in flight when the operator hits Ctrl-C.
	hangPost bool

	// fansOn, when true, puts the fan plug in the off state: /fans then
	// advertises only fans-on, never alongside fans-off (the real routes
	// gate the two on opposite plug states -- see powerapi's fanRoutes), and
	// POST /fans/on answers with the re-rendered /fans entity, as the real
	// setFans does. It exists for tests of a synchronous success's
	// follow-up; off by default, so every older test sees the plug on and
	// the fans-off advertisement it was written against.
	fansOn bool

	// rootActions, powerActions and statusActions are what GET /, GET
	// /power and GET /status advertise. All are empty unless a test sets
	// them: the real root renders no actions since the section folders, the
	// real /power folder renders its possible host power actions, and the
	// real /status its possible Power and AC actions -- see
	// TestRunStatusLists*.
	rootActions   []Action
	powerActions  []Action
	statusActions []Action

	// statusEntities is what GET /status carries besides its actions. Empty
	// unless a test sets it: a /status with no hosts and neither plug.
	statusEntities []Entity

	mu        sync.Mutex
	forceSent []string // the "force" form value on every POST /fans/off, in order
	gets      []string // the path of every GET, in order
}

func newFakeAPI(t *testing.T, wantKey string) *fakeAPI {
	t.Helper()
	f := &fakeAPI{wantKey: wantKey}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) handle(w http.ResponseWriter, r *http.Request) {
	// Every route, root included, requires the key: internal/httpapi/server.go's
	// Server.serve calls s.auth.Check(req.APIKey) unconditionally before
	// dispatching to any handler, and docs/CLIENT.md says a client MUST send
	// X-API-Key on every request with no root exception. Client.do (client.go)
	// always sets the header regardless of route, so this gate never sees an
	// unauthenticated request in the correct-key tests below.
	if r.Header.Get("X-API-Key") != f.wantKey {
		w.WriteHeader(http.StatusUnauthorized)
		writeEntity(w, Entity{Properties: map[string]any{"message": "bad API key"}})
		return
	}

	if r.Method == http.MethodGet {
		f.mu.Lock()
		f.gets = append(f.gets, r.URL.Path)
		f.mu.Unlock()
	}

	switch {
	case r.URL.Path == "/" && r.Method == http.MethodGet:
		f.handleRoot(w)
	case r.URL.Path == "/power" && r.Method == http.MethodGet:
		writeEntity(w, Entity{Class: []string{"power", "section"}, Actions: f.powerActions})
	case r.URL.Path == "/ac-control" && r.Method == http.MethodGet:
		f.handleACControl(w)
	case r.URL.Path == "/fans" && r.Method == http.MethodGet:
		f.handleFans(w)
	case r.URL.Path == "/fans/off" && r.Method == http.MethodPost:
		f.handleFansOff(w, r)
	case r.URL.Path == "/fans/on" && r.Method == http.MethodPost && f.fansOn:
		f.handleFansOn(w)
	case r.URL.Path == "/status" && r.Method == http.MethodGet:
		// No hosts and no plugs unless a test sets statusEntities: enough
		// for showStatus to render.
		writeEntity(w, Entity{Class: []string{"status"}, Entities: f.statusEntities, Actions: f.statusActions})
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

// handleRoot answers GET / with the section-folder links runAction needs to
// reach the power actions ("power") and fans-off ("ac-control"), and "status"
// for the post-action showStatus.
func (f *fakeAPI) handleRoot(w http.ResponseWriter) {
	writeEntity(w, Entity{
		Properties: map[string]any{"apiVersion": float64(SupportedAPIVersion)},
		Links: []Link{
			{Rel: []string{"power"}, Href: "/power"},
			{Rel: []string{"ac-control"}, Href: "/ac-control"},
			{Rel: []string{"status"}, Href: "/status"},
		},
		Actions: f.rootActions,
	})
}

// handleACControl answers GET /ac-control with the fans plug link.
func (f *fakeAPI) handleACControl(w http.ResponseWriter) {
	writeEntity(w, Entity{
		Class: []string{"ac-control", "section"},
		Links: []Link{{Rel: []string{"fans"}, Href: "/fans"}},
	})
}

// handleFans answers GET /fans. With the plug on (the default) it advertises
// fans-off with a required force checkbox -- the same shape the power surface
// declares and the Router advertises, which is what makes Client.Perform
// decide whether to fill the field -- unless coldSnapshot is set, in which
// case the field is omitted entirely, mirroring a cheap snapshot that read the
// rack as idle. With fansOn set the plug is off and only fans-on is offered.
func (f *fakeAPI) handleFans(w http.ResponseWriter) {
	if f.fansOn {
		writeEntity(w, fansEntity(false, Action{
			Name:    "fans-on",
			Title:   "Switch the rack fans on",
			Method:  http.MethodPost,
			Href:    "/fans/on",
			CLIVerb: "fans on",
		}))
		return
	}
	writeEntity(w, fansEntity(true, f.fansOffAction()))
}

// fansOffAction is the fans-off advertisement: see handleFans.
func (f *fakeAPI) fansOffAction() Action {
	action := Action{
		Name:    "fans-off",
		Title:   "Switch the rack fans off",
		Method:  http.MethodPost,
		Href:    "/fans/off",
		CLIVerb: "fans off",
	}
	if !f.coldSnapshot {
		action.Fields = []Field{
			{Name: "force", Type: "checkbox", Title: "hosts may still be running", Required: true},
		}
	}
	return action
}

// fansEntity is the /fans resource in the shape powerapi's handleFans
// renders it: the plug's state plus the one action that state allows.
func fansEntity(on bool, action Action) Entity {
	return Entity{
		Class:      []string{"fans"},
		Properties: map[string]any{"on": on, "ip": "10.30.0.99"},
		Links:      []Link{{Rel: []string{"self"}, Href: "/fans"}},
		Actions:    []Action{action},
	}
}

// handleFansOn answers POST /fans/on with the re-rendered /fans entity, now
// on and offering fans-off -- what the real setFans returns.
func (f *fakeAPI) handleFansOn(w http.ResponseWriter) {
	writeEntity(w, fansEntity(true, f.fansOffAction()))
}

// handleFansOff answers POST /fans/off, recording the "force" form value the
// tests assert on and reporting a synchronous state change -- fans-off never
// runs as a background job on the real server either.
//
// In coldSnapshot mode it also enforces the stricter half of the real gate:
// a request without force=true is 409ed, standing in for powerapi's
// rackStillBusy finding a host up even though the (omitted) advertisement
// above was built from a snapshot that read the rack as cold.
func (f *fakeAPI) handleFansOff(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	force := r.PostForm.Get("force")
	f.mu.Lock()
	f.forceSent = append(f.forceSent, force)
	f.mu.Unlock()
	if f.hangPost {
		<-r.Context().Done()
		return
	}

	if f.coldSnapshot && force != "true" {
		w.WriteHeader(http.StatusConflict)
		writeEntity(w, Entity{Properties: map[string]any{
			"message": "the rack may still be drawing power; re-send with force=true",
		}})
		return
	}
	writeEntity(w, Entity{Properties: map[string]any{"on": false}})
}

// forceValues returns the "force" field sent with every POST /fans/off so
// far, in order.
func (f *fakeAPI) forceValues() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.forceSent...)
}

// getPaths returns the path of every GET served so far, in order.
func (f *fakeAPI) getPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.gets...)
}

func writeEntity(w http.ResponseWriter, e Entity) {
	w.Header().Set("Content-Type", "application/vnd.siren+json")
	w.Header().Set("X-F3sctl-Node", "test-node")
	_ = json.NewEncoder(w).Encode(e)
}

// newTestClient builds a Client against srv the same way runRemote
// (internal/cli/remote.go) does in production: through client.New, not by
// constructing a &Client{} literal, so a bug in the constructor itself (see
// mz0) would be caught here rather than bypassed.
func newTestClient(t *testing.T, base, key string) *Client {
	t.Helper()
	c, err := New(base, key, config.Default(), io.Discard)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c
}

// TestRunFansOffForceSendsTheForceFieldWhenAdvertised is the end-to-end
// regression coverage for the --remote --force path: internal/cli/remote.go's
// runRemote -> client.Run -> Client.runAction -> Client.Perform -> Client.do,
// against a real (fake) HTTP server rather than mocked at any layer in
// between. Before this test, that whole chain ran at 0% coverage: the only
// exercised client code was ActionForVerb, jobWaitTimeout and the parseX
// helpers, all called directly rather than through an HTTP round trip.
//
// The assertion that matters is not "the command succeeded" but that the
// server actually received force=true -- the field Perform fills in only
// because /fans advertised it as a required checkbox on the fans-off action.
func TestRunFansOffForceSendsTheForceFieldWhenAdvertised(t *testing.T) {
	api := newFakeAPI(t, "correct-key")
	c := newTestClient(t, api.srv.URL, "correct-key")

	if err := Run(context.Background(), c, []string{"fans", "off"}, true); err != nil {
		t.Fatalf("Run(fans off, force=true): %v", err)
	}

	got := api.forceValues()
	if len(got) != 1 || got[0] != "true" {
		t.Fatalf("force values sent to POST /fans/off = %v, want exactly one \"true\"", got)
	}
}

// TestRunFansOffWithoutForceIsRefusedBeforeAnyRequestIsSent pins the other
// half: Perform refuses locally (see client.go Perform) when a required
// checkbox is not confirmed, so an unconfirmed `fans off` must never even
// reach the server -- there is no ambiguity here between "the server said no"
// and "the client never asked".
func TestRunFansOffWithoutForceIsRefusedBeforeAnyRequestIsSent(t *testing.T) {
	api := newFakeAPI(t, "correct-key")
	c := newTestClient(t, api.srv.URL, "correct-key")

	err := Run(context.Background(), c, []string{"fans", "off"}, false)
	if err == nil {
		t.Fatal("Run(fans off, force=false) succeeded; the required checkbox was never confirmed")
	}
	if !strings.Contains(err.Error(), "needs confirmation") {
		t.Errorf("error = %v, want it to say confirmation is needed", err)
	}
	if got := api.forceValues(); len(got) != 0 {
		t.Errorf("POST /fans/off calls = %v, want none: refused before the request went out", got)
	}
}

// TestRunFansOffForceIsSentEvenWhenTheColdSnapshotOmittedTheField is the gz0
// regression: the cheap snapshot behind /fans's advertisement read the rack
// as cold, so the "force" checkbox is not offered at all, but the caller
// passed --force anyway. Before the fix, Client.Perform only ever filled
// fields the advertisement listed, so this posted an empty form and got the
// same 409 handleFansOff (fake and real) returns for an unconfirmed request
// -- even though the user did everything right. The fix (client.go's
// Perform) sends "force=true" whenever confirm is true, regardless of
// whether the field was advertised, so this must now succeed in one request
// with no retry.
func TestRunFansOffForceIsSentEvenWhenTheColdSnapshotOmittedTheField(t *testing.T) {
	api := newFakeAPI(t, "correct-key")
	api.coldSnapshot = true
	c := newTestClient(t, api.srv.URL, "correct-key")

	if err := Run(context.Background(), c, []string{"fans", "off"}, true); err != nil {
		t.Fatalf("Run(fans off, force=true) against a cold-snapshot advertisement: %v", err)
	}

	got := api.forceValues()
	if len(got) != 1 || got[0] != "true" {
		t.Fatalf("force values sent to POST /fans/off = %v, want exactly one %q despite no advertised field (gz0)", got, "true")
	}
}

// TestRunFansOffWithoutForceStill409sWhenTheConfirmingProbeDisagrees pins the
// other half: when the caller did NOT pass --force, the client must still
// send nothing (there is no override to send), and a cold-snapshot
// advertisement whose confirming probe finds a host up must still surface as
// a 409 -- the fix sends an unsolicited force only when the user actually
// asked for it, never fabricates one.
func TestRunFansOffWithoutForceStill409sWhenTheConfirmingProbeDisagrees(t *testing.T) {
	api := newFakeAPI(t, "correct-key")
	api.coldSnapshot = true
	c := newTestClient(t, api.srv.URL, "correct-key")

	err := Run(context.Background(), c, []string{"fans", "off"}, false)
	if err == nil {
		t.Fatal("Run(fans off, force=false) succeeded even though the confirming probe found a host up")
	}

	got := api.forceValues()
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("force values sent to POST /fans/off = %v, want exactly one empty value: no --force was passed", got)
	}
}

// TestRunRejectsAWrongAPIKey is the negative case for authentication: a key
// the server does not recognise must surface as the same "rejected the key"
// error do() reports for a genuine 401, not a generic HTTP failure -- and it
// must not be confused with the force-refusal error above.
func TestRunRejectsAWrongAPIKey(t *testing.T) {
	api := newFakeAPI(t, "correct-key")
	c := newTestClient(t, api.srv.URL, "wrong-key")

	err := Run(context.Background(), c, []string{"fans", "off"}, true)
	if err == nil {
		t.Fatal("Run with a wrong API key succeeded")
	}
	if !strings.Contains(err.Error(), "rejected the key") {
		t.Errorf("error = %v, want it to say the key was rejected", err)
	}
}

// TestRootRejectsAMalformedResponse pins do()'s other failure mode: a 200
// whose body is not a Siren entity at all (e.g. a CGI script that crashed and
// dumped a stack trace to stdout instead of JSON) must be reported as an
// unparseable response, not panic or silently decode into a zero-value
// Entity that the rest of the client then acts on as if the API said nothing
// is possible.
func TestRootRejectsAMalformedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "not json")
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, "any-key")
	_, err := c.Root(context.Background())
	if err == nil {
		t.Fatal("Root() against a malformed response succeeded")
	}
	if !strings.Contains(err.Error(), "not an entity") {
		t.Errorf("error = %v, want it to say the body was not an entity", err)
	}
}

// TestRunReportsAnUnreachableServer pins do()'s network-failure path: the API
// being unreachable must read as "cannot reach the API", distinct from both
// the auth rejection and the confirmation refusal above, since an operator
// diagnosing a failure needs to know which of "wrong key", "wrong answer" or
// "no answer at all" happened.
func TestRunReportsAnUnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	base := srv.URL
	srv.Close() // closed before any request is made, so the port refuses the connection

	c := newTestClient(t, base, "any-key")
	err := Run(context.Background(), c, []string{"fans", "off"}, true)
	if err == nil {
		t.Fatal("Run against a closed server succeeded")
	}
	if !strings.Contains(err.Error(), "cannot reach the f3sctl API") {
		t.Errorf("error = %v, want it to say the API could not be reached", err)
	}
}

// TestRunInterruptedWhileTheActionIsInFlight pins what a Ctrl-C during the
// action's POST reports. The server may already have acted -- for a power
// action, started a job that runs on regardless -- so it must not read as
// "cannot reach the API", and it must say how to check.
func TestRunInterruptedWhileTheActionIsInFlight(t *testing.T) {
	api := newFakeAPI(t, "secret")
	api.hangPost = true
	c, out := newCapturingClient(t, api.srv.URL, "secret")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)

	err := Run(ctx, c, []string{"fans", "off"}, true)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "cannot reach") {
		t.Fatalf("Run = %v, want a wrapped context.Canceled, not an unreachable API", err)
	}
	if got := api.forceValues(); len(got) != 1 {
		t.Fatalf("POST /fans/off calls = %v, want the one request the cancel interrupted", got)
	}
	got := out.String()
	for _, want := range []string{"in flight", "may already have acted", "f3sctl --remote power status"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q, want it to contain %q", got, want)
		}
	}
}
