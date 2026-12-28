# Writing an f3sctl API client

This guide and its linked sections define the **normative** Siren contract.
The [registry tests](../internal/httpapi/registry_test.go) check the API
against that contract.

> **Fetch the root. Render what it offers. Never build a URL.**

## [1. The two constants](CLIENT/discovery.md#1-the-two-constants)

Configure the base URL and send the API key in the request header.

## [2. The discovery loop](CLIENT/discovery.md#2-the-discovery-loop)

Check the API version and follow links by relation.

## [3. The golden rule](CLIENT/discovery.md#3-the-golden-rule)

Use only advertised actions and their supplied URLs.

## [4. State: what to show the user](CLIENT/state.md#4-state-what-to-show-the-user)

Read host probes and plug status. For details, see the following topics.

### [Two power groups](CLIENT/power.md#two-power-groups)

### [The fans may be left running](CLIENT/power.md#the-fans-may-be-left-running)

### [Waking hosts and starting guests separately](CLIENT/power.md#waking-hosts-and-starting-guests-separately)

### [Power cycle](CLIENT/power.md#power-cycle)

### [Stuck job: recovering the plugs](CLIENT/power.md#stuck-job-recovering-the-plugs)

### [Monitoring mute](CLIENT/monitoring.md#monitoring-mute)

### [Gogios alerting](CLIENT/monitoring.md#gogios-alerting)

## [5. Actions that take time](CLIENT/jobs.md#5-actions-that-take-time)

Match the accepted job ID and respect the [poll deadline](CLIENT/jobs.md#poll-deadline).

### [Watching an operation advance](CLIENT/jobs.md#watching-an-operation-advance)

## [6. Rendering fields](CLIENT/actions.md#6-rendering-fields)

Show [confirmation prompts](CLIENT/actions.md#confirming-a-plug-cut) and handle
[plug conflicts](CLIENT/actions.md#plug-conflicts) before retrying.

## [7. Errors](CLIENT/actions.md#7-errors)

Interpret the HTTP status, message and network failures.

## [8. Races between clients](CLIENT/actions.md#8-races-between-clients)

Refresh unavailable actions when another client starts a job.

## [9. Two nodes serve this API](CLIENT/jobs.md#9-two-nodes-serve-this-api)

Handle peer outages and responses from different API nodes.

## [10. A complete cycle](CLIENT/example.md#10-a-complete-cycle)

Walk through discovery, shutdown and job polling.

## [11. Versioning](CLIENT/versioning.md#11-versioning)

Check stable names, optional additions and the OpenAPI description.

## Reference client

The [reference client](client-reference.js) discovers paths from Siren
responses. It uses dependency-free JavaScript that you can adapt for
PebbleKit JS. Its `selftest` command checks discovery against a running API.
For an offline check, run `node --test docs/client-reference.test.js`.
To request status from a configured API, run this from the repository root.

```sh
F3SCTL_URL=https://f3s.buetow.org/cgi-bin/f3sctl/ F3SCTL_KEY=... node docs/client-reference.js status
```
