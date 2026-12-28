# From discovery to shutdown

[← API client guide](../CLIENT.md)

## 10. A complete cycle

These excerpts show the default cluster up, f2 down and both plugs on.
The examples omit unrelated links and actions. Always use the actual
[advertised URLs](discovery.md#3-the-golden-rule).

```http
GET /cgi-bin/f3sctl/ HTTP/1.1
X-API-Key: ...
```
```json
{ "class": ["f3sctl"],
  "properties": { "apiVersion": 1, "version": "v0.14.1", "node": "pi0" },
  "links": [
    { "rel": ["power"],      "href": "/cgi-bin/f3sctl/power",      "title": "Power control" },
    { "rel": ["ac-control"], "href": "/cgi-bin/f3sctl/ac-control", "title": "AC control" },
    { "rel": ["gogios"],     "href": "/cgi-bin/f3sctl/gogios",     "title": "Gogios status and alerting" },
    { "rel": ["status"],     "href": "/cgi-bin/f3sctl/status" },
    { "rel": ["job"],        "href": "/cgi-bin/f3sctl/job" } ] }
```

The root is a **folder index**: it never carries actions. Its section
folders — Power control, AC control, and Gogios — are where the operations
live, each following its own domain. (`/status` also carries the Power and AC
folders' actions, so a status view can offer them without a second request;
the Gogios actions — the mute pair and `gogios cache clear` — are only on
`/gogios`, plus the mute pair on `/monitoring`.)

```json
{ "class": ["power", "section"],
  "title": "Power control",
  "links": [ { "rel": ["status"], "href": "/cgi-bin/f3sctl/status" } ],
  "actions": [
    { "name": "power-off", "method": "POST", "href": "/cgi-bin/f3sctl/power/off" },
    { "name": "f2-on",     "method": "POST", "href": "/cgi-bin/f3sctl/power/f2/on" } ] }
```

```json
{ "class": ["ac-control", "section"],
  "title": "AC control",
  "links": [
    { "rel": ["fans"], "href": "/cgi-bin/f3sctl/fans" },
    { "rel": ["ac"],   "href": "/cgi-bin/f3sctl/ac" } ],
  "actions": [
    { "name": "fans-off", "method": "POST", "href": "/cgi-bin/f3sctl/fans/off", "fields":
      [{ "name": "force", "type": "checkbox", "required": true, "value": false,
         "title": "Hosts may still be running (f0, f1, f3 still running): the rack fans keep them cool, so switching the plug off now risks overheating. Confirm to proceed." }] },
    { "name": "ac-off",   "method": "POST", "href": "/cgi-bin/f3sctl/ac/off",   "fields":
      [{ "name": "force", "type": "checkbox", "required": true, "value": false,
         "title": "Hosts may still be running (f0, f1, f3 still running): cutting mains AC now hard-powers them off and risks ZFS / bhyve damage. Shut them down first, or confirm to proceed." }] } ] }
```

The cluster is already up, so Power control omits `power-on`. It can still
offer `f2-on`. AC control omits `fans-on` and `ac-on` because both plugs are
on. Render the [confirmation fields](actions.md#confirming-a-plug-cut)
for the two plug cuts.

The Gogios folder (`rel: gogios`, class `gogios, section`) is the same idea for
the alerting domain: its links lead to each report drill-down and to
`/monitoring` (the mute resource), and it carries the whole family's controls
— the mute/unmute pair and the cache clear. A client's Gogios menu opens
there, not across six root-level drill-down entries.

Submit the advertised shutdown action.

```http
POST /cgi-bin/f3sctl/power/off HTTP/1.1
X-API-Key: ...
Content-Length: 0
```
```json
{ "class": ["job"],
  "properties": { "id": "c8fe5f2131c26ed3", "action": "off",
                  "staleAfterSeconds": 2880, "state": "running", "node": "pi0", "rc": null } }
```
After `202 Accepted`, follow the [job link](jobs.md#5-actions-that-take-time)
and match the ID. Use the status link to watch the hosts go quiet. The
power folder offers **no** power actions at all, because a job is running,
and AC control offers no plug switches either: this job drives the fan plug
itself, and every plug switch is withheld during any job (see
[Stuck job: recovering the plugs](power.md#stuck-job-recovering-the-plugs)).

When it finishes, the power folder offers `power-on`, and AC control offers
`fans-on` once the plug is off.
