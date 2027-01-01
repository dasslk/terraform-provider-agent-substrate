# Design

How the provider maps Agent Substrate's gRPC API onto OpenTofu resources, and
why.

Everything about the API below was read in the source of
[agent-substrate/substrate](https://github.com/agent-substrate/substrate) at tag
`v1.1.0` (commit `16a64bf`). Paths such as `controlapi/actor.go` are under
`cmd/ateapi/internal/` there. What has been tried against a
running Substrate is listed under [Tests](#tests).

The provider runs unattended: nobody reads its plans or its warnings. So
whatever can lose data is an error unless the configuration allows it, and
warnings are never the only signal.

## Where the API is not what one would expect

| # | Expectation | Source | Consequence here |
| --- | --- | --- | --- |
| 1 | After a template change the actor starts with the new template's files, and unsaved work is lost | A snapshot taken under another template is restored at `VOLUMES` fidelity (`templateReplaced`, `controlapi/workflow_resume.go`). **Data in the template's volumes survives. Memory and the root filesystem do not**, even when they were suspended durably just before | Documentation and errors say exactly this. Work belongs in a `durableDir` volume |
| 2 | The template can change while the actor is `SUSPENDED` | Also required: **identical `volumes`**, identical `volumeMounts` in every container both templates have, and the same snapshot location once the actor owns a snapshot (`validatedActorMutation`, `controlapi/actor.go`) | Adding a volume to a template needs a new actor. The provider checks volumes and mounts *before* it suspends anything |
| 3 | Suspend first, then update | `SuspendActor` works from `RUNNING` (or continues `SUSPENDING`). A `CRASHED` actor can only become `SUSPENDED` through `RevertActor`, which the provider never calls | A crashed actor's template change always fails, whatever `allow_template_change_to` says. The error names the crash and the manual command |
| 4 | Keep the server's answer; if the live object differs, show it as drift | The server fills in defaults **on every read** (`unmarshalStored`, `store/atepg/atepg.go`). A Substrate upgrade that adds a default changes the answer for objects nobody touched | Harmless for egress rules (one in-place update). For templates it would **replace every template**, so they are compared by uid instead; see [Drift](#how-drift-is-found) |
| 5 | On `Aborted`, read again and retry, unless the uid changed | `Aborted` has three causes: version conflict, uid conflict, and "another operation is in progress". Only the message text differs | The provider never parses messages. It reads again and compares the uid itself |
| 6 | A template in use cannot be deleted | The server **allows it without a check**, and it breaks actors. See the next section | The provider checks, and refuses |

## Deleting a template that is in use

`DeleteActorTemplate` (`controlapi/workflow_template_delete.go`) deletes the
golden actor, the golden tag *with its snapshot*, and the template. It never
looks at the actors that use the template. Afterwards:

| Actor | Effect |
| --- | --- |
| `RUNNING` | Keeps running, but **can no longer be suspended**: suspending needs the template. Its state cannot be saved, and changing its template needs `SUSPENDED` |
| `SUSPENDED` | Cannot resume until it is pointed at another template. That still works, and the volume check is then skipped |
| Any actor that has never been suspended since it was created from the golden snapshot | It only *borrows* the golden tag's snapshot (`owner: SNAPSHOT_OWNER_TAG`), which is now gone. If it is resumed from that snapshot it becomes `CRASHED` (upstream's `TestResumeActor_GoldenSnapshotMissing`), and a revert leads back to the same missing snapshot |

The third row also hits the recommended pattern. An actor that was created but
never suspended keeps the borrowed snapshot when its template changes
(`UpdateActor` does not touch `status`). Deleting the old template then breaks
an actor that no longer refers to it.

**The order that follows:** create the new template, point *every* actor at it,
then delete the old one. For actors in the same configuration, a reference
(`template = substrate_actor_template.x.name`) plus `create_before_destroy`
gives this order, and a failed actor update keeps the old template.

**The provider's own check.** The configuration cannot know about other actors,
so before deleting a template the provider lists the actors of all atespaces
and refuses if one

- names this template, or
- holds a snapshot with `owner: TAG` and this template's uid.

The template's own golden actor (named after the template's uid) is skipped. The
error lists the actors and what to do. Two limits:

- **It is not atomic.** The server offers no such guard. An actor that is created
  or pointed at the template between the check and the delete is missed, and ends
  up as in the table above.
- Listing across all atespaces needs the *global viewer* role. Without it the
  delete fails rather than checking only a part. A principal that manages
  `substrate_atespace` is a global owner and has it already.

## Provider configuration

| Argument | Environment | Notes |
| --- | --- | --- |
| `endpoint` | `SUBSTRATE_ENDPOINT` | Required, `host:port`, dialled as `dns:///host:port` |
| `server_name` | `SUBSTRATE_SERVER_NAME` | Default: the endpoint's host |
| `ca_file` | `SUBSTRATE_CA_FILE` | Required. The only trusted roots; system roots are not used |
| `token_file` | `SUBSTRATE_TOKEN_FILE` | Required. Read again for every call, whitespace trimmed, empty is an error |
| `preview` | `SUBSTRATE_PREVIEW` | Default `false`. Sends `ate-preview-allowed: true` |

The configuration wins over the environment. As in
`internal/ateclient/builder.go`: TLS 1.3 minimum, `round_robin`, and the token as
per-RPC credentials with `RequireTransportSecurity() == true`. gRPC asks for
those only after the handshake has verified the server, so a wrong CA never sees
the token. There is no insecure option. Errors name the token's file, never its
content, and request metadata is not logged.

Unlike the token, `ca_file` is read once per run: a provider process lives for
one plan or apply.

Unknown values (for example a path that comes from another resource) are an
error, because no resource could be read.

The type name is `substrate`, the address is `dasslk/agent-substrate`.

## Resources

All have `timeouts` and import. Names are checked at plan time as DNS labels (at
most 63 characters). "Replace" means the old object is deleted.

### `substrate_atespace`

| Attribute | Kind | Change |
| --- | --- | --- |
| `name` | required | replace |
| `uid` | computed | |

Import ID: `name`. Deleting one that still holds actors, templates, tags or
external volumes fails with the server's message. That includes tags created
outside OpenTofu.

### `substrate_atespace_access_policy`

| Attribute | Kind | Change |
| --- | --- | --- |
| `atespace` | required | replace |
| `bindings` | required map: role to set of members | in place, whole policy |
| `uid`, `unknown_fields` | computed | |

Import ID: `atespace`. There is at most one policy per atespace, named
`default`. A create that finds one fails and points to `import`.

The bindings are a map and not protojson as the egress rules are: the message is
small, a map allows each role only once, as the server does
(`validateBindings`, `apivalidation/access_policy.go`), and sets make the order
irrelevant without a comparison of our own. A new field in `Binding` needs a new
schema. Roles and the member format are checked at plan time; the limit of 1500
members is left to the server.

An update reads uid and version and replaces the whole policy.

**What deleting it means.** `DeleteAtespaceAccessPolicy`
(`store/atepg/access_policy.go`) removes the row and, in the same transaction,
every grant stored on the atespace (`DeleteAtespacePolicies`,
`authz/policy_manager.go`). What remains comes from the global scope
(`authz/model.fga`): global owners, which include the bootstrap owners
(`authz/authorizer.go`), global viewers, and the system components. Everybody
else whose role on the atespace came from this policy loses it with the next
call, which includes using its templates and tags from elsewhere. Actors are not
touched. Only a global owner can create the policy again.

There is **no deletion protection**: deleting takes access away and gives none,
and a global owner can restore it. So an unattended run can remove every role on
the atespace, by a destroy or by `bindings = {}`. The documentation warns that the provider's own
principal can lock itself out that way, and asks for `depends_on` then, so that
a destroy removes the policy last. The provider does not know its principal's
roles and does not try to guess.

### `substrate_actor_template`

| Attribute | Kind | Change |
| --- | --- | --- |
| `atespace`, `name` | required | replace |
| `spec_json` | required | replace if the meaning changes; formatting, key order and `snake_case` keys do not count |
| `wait_for_golden_snapshot` | optional, default `true` | in place, no call; only used on create |
| `uid` | computed | |

Import ID: `atespace/name`. At plan time `spec_json` is parsed strictly as
protojson. Unknown fields, `metadata` and `status` are errors. The server's other
rules (image pinned by digest, limits required) are left to the server.

`spec_json` is stored in the state in clear text, environment variables included.
The documentation says to keep secrets out of it and use egress credential
injection.

**The pattern that works**, used in every example:

```hcl
locals {
  spec = jsonencode({ ... })
}

resource "substrate_actor_template" "workspace" {
  atespace  = substrate_atespace.example.name
  name      = "workspace-${substr(sha256(local.spec), 0, 8)}"
  spec_json = local.spec

  lifecycle { create_before_destroy = true }
}
```

With a fixed name, `create_before_destroy` fails with `AlreadyExists`, and
without it the delete is refused while an actor uses the template. Both are safe
failures.

**Waiting for the golden snapshot.** Poll until `golden_tag` is set (success) or
`error_message` is non-empty (final, an error), for at most 10 minutes by default. No wait if the mode is
`GOLDEN_SNAPSHOT_MODE_DISABLED`. The timeout's message says that the golden actor
needs a free worker that matches the template's `workerSelector` and is large
enough, and gives the golden actor's name and state. An actor created before the
tag exists starts cold and stays so, hence the default.

**If the wait fails, the provider deletes the template it just created** and
reports the error. Otherwise OpenTofu would keep it as tainted, and replacing a
tainted resource with `create_before_destroy` under an unchanged name fails with
`AlreadyExists` on every later run. The delete carries the uid that this run's
create returned, so it can never hit another template, and it goes through the
same in-use check. It has two minutes of its own, also after an interrupt. The
error contains the server's message and the result of the cleanup. If the cleanup
fails, the template stays in the state.

### `substrate_actor`

| Attribute | Kind | Change |
| --- | --- | --- |
| `atespace`, `name` | required | replace |
| `template` | required | in place, see below |
| `template_atespace` | optional, default: `atespace` | in place, as `template` |
| `worker_selector` | optional map, 1 to 10 labels | in place in any state; takes effect at the next resume |
| `allow_template_change_to` | optional | in place, no call |
| `deletion_protection` | optional, default `true` | in place, no call |
| `uid`, `state` | computed | |

Import ID: `atespace/name`. An import sets `deletion_protection = true`.

The provider never calls `ResumeActor` or `RevertActor`. A new actor is
`SUSPENDED`, and after a template change it stays `SUSPENDED` until something
resumes it. `state` is refreshed but never causes a change. An `output` of
`state` does change with it, so the documentation advises against one.

**Changing the template** always loses the actor's memory and root filesystem,
running or suspended; only the data in the template's volumes stays. So it needs
a permission that names its target: the change is allowed only if
`allow_template_change_to` equals the new template's name. A boolean would stay
set and allow the next change too. This value stops matching by itself.

If the template moves to another atespace (`template_atespace` changes), the
value must be `atespace/name`. Otherwise a value left over from the last change
would allow a move to a template of the same name elsewhere.

While planning:

1. Not allowed: fail. The error says what is lost and what stays, and which value
   allows it.
2. If both templates exist, compare their volumes and mounts, and fail if they
   differ. A template created in the same run does not exist yet; then this
   happens in step 4.
3. `CRASHED`: fail. The error gives the command that a person has to decide on:
   `kubectl ate revert actor <name> -a <atespace>`.

While applying:

4. Read the actor, check the uid, and repeat 1 to 3 before anything is suspended.
5. `RESUMING`, `REVERTING`: wait until it settles.
6. `RUNNING`, `SUSPENDING`: `SuspendActor` with `DURABILITY_MODE_SYNCHRONOUS`, guarded by uid and
   version. For `SUSPENDING` the call finishes a suspend that was broken off.
7. `UpdateActor`. If something resumed the actor in between (the ingress router
   does this on any request), start again at 4, within the timeout.

Unless the actor is suspended already, the check in step 2 also refuses templates
with another `storageLocation`: the server would refuse them too, but only after
the actor was suspended.

If somebody changed the template by hand, undoing that is a template change as
well, and needs the same permission.

The update starts from the object just read and changes only `actor_template` and
`worker_selector`, so `source_tag` and fields this client does not know are kept.

**Deletion protection** looks at the value in the *state*, so `false` has to be
applied first. It is checked while planning, before anything else is destroyed,
and again before the delete, because the provider does not see a replacement in the
plan that comes from `-replace` or `replace_triggered_by`. It stops destroys and replacements by OpenTofu, not
deletes through other clients.

### `substrate_egress_policy`

| Attribute | Kind | Change |
| --- | --- | --- |
| `atespace`, `actor` | required | replace |
| `rules_json` | required | in place, whole list |
| `uid` | computed | |

Import ID: `atespace/actor`. `rules_json` is a JSON list of `EgressRule`, parsed
strictly at plan time. `[]` is valid and denies everything.

An actor without a policy has no egress at all, so the time between creating an
actor and its policy is closed, not open. A policy that already exists is an
error that points to `import`; it is never taken over silently.

**Recommended when nobody watches the runs: a configuration and state of its own,
without the actor**, and `atespace` and `actor` as plain names:

```hcl
resource "substrate_egress_policy" "workspace" {
  atespace   = "team-a"
  actor      = "workspace"
  rules_json = jsonencode([...])
}
```

OpenTofu skips everything that depends on a failed resource, and a failed plan
applies nothing. In a shared configuration, a refused template change would
therefore also stop the repair of the policy. In separate ones it does not. The
resource needs nothing from the actor but its name:

- If the actor does not exist yet, the create fails and says that. The next run
  succeeds.
- The server deletes the policy together with its actor. After the actor was
  recreated, the next run creates the policy again. Until then the actor has no
  egress.

In a shared configuration, add
`lifecycle { replace_triggered_by = [substrate_actor.workspace.uid] }`, because
replacing the actor does not change the policy's own arguments.

A policy change reaches new requests, but not connections that are already open
through `tlsPassthrough` or as WebSockets. The documentation says so.

## How drift is found

### Egress rules

Rules are compared as protobuf messages, not as text. Before comparing:

- `rules` are sorted by content, because they are an unordered set;
- so are the lists the API declares as sets: `hostnames`, `ports.numbers`,
  `audiences` (also of an actor JWT), `resources`, `scopes`, and `replaceHeaders` (keyed by header).
  `additionalParameters` is ordered and stays as it is.

This makes `900` and `"900"`, `tls_passthrough` and `tlsPassthrough`, and any
order equal.

1. **After a write** the server's answer goes into private state, together with the
   `rules_json` it answers.
2. **On read** the live rules are compared with it. Equal: that `rules_json` goes
   into the state. Different: the live rules go into `rules_json`, the plan shows them,
   and the apply replaces the whole policy.
3. **In the plan** a configuration that only looks different from the state plans
   no change.

The content decides, not `metadata.version`, so a change is found even if the
database was restored from a backup.

**A new server default** after an upgrade shows up as one difference. The apply
writes the configured rules again, and the server's new answer replaces the old one
in private state. The next plan is empty.

**Fields this client does not know.** A newer server could hold a rule with a
field that `v1.1.0` has no name for. protojson leaves such a field out silently,
and a widened policy would look unchanged. The comparison therefore includes
unknown fields, and the state shows them under an extra key, so they are found
and overwritten like any other change.

**Import** has no earlier answer to compare with. For that case the provider
knows the server's current defaults: port 80 for `http`, 443 for `https`, and for
templates the fidelity, golden snapshot mode, and probe path and timeout. If a
later server adds one, an imported policy gets one harmless update. An imported
template would plan a replacement, which the in-use check stops.

### Templates

A template cannot change after it was created: there is no update call. The same
uid therefore means the same spec, and the provider does not compare content. This
is what keeps a Substrate upgrade from replacing every template. A different uid
means that somebody deleted and recreated it; see below.

### Access policies

Bindings and members are compared as sets; the server adds no defaults to them
(`applyAccessPolicyDefaults`). Fields this client does not know are shown in
`unknown_fields`, which the plan expects to be empty, so the next apply writes
the policy again without them. As for egress rules, what the server answered to
the last write is kept in private state, so a new server default does not stay a
difference.

### Atespaces and actors

Atespaces have nothing but a name. For actors, `template`, `template_atespace` and
`worker_selector` are compared directly.

### Recreated under the same name

For an **egress policy** or an **access policy** this is drift like any other.
There is only one, and a policy that somebody deleted and wrote anew must not escape the comparison. The
provider takes the new uid into the state, compares the rules, and repairs them.

For the **other resources**, if a read finds another uid than the state, the managed object is gone and a
different one has its name. The provider removes the resource from the state. The
next apply tries to create it and fails with `AlreadyExists` and a hint to import.
It does not adopt the stranger, because a later destroy would then delete
something OpenTofu never created. Under a controller that applies again and again, the
resource stays failed until somebody decides.

## What is destructive

| Change | Lost | Default |
| --- | --- | --- |
| Destroy or replace an actor | Everything, its snapshot and external volumes included | Refused (`deletion_protection`) |
| Change an actor's template | Memory and root filesystem; the data in its volumes stays | Refused (`allow_template_change_to`) |
| Delete a template | Golden snapshot; breaks actors that use it | Refused while in use |
| Delete an atespace | Its access policy | Refused by the server unless empty |
| Delete an access policy | Every role granted on the atespace | Allowed |
| Delete an egress policy | Nothing stored; the actor loses all egress | Allowed |

## Calls, conflicts and errors

- **Updates** send the uid and version just read. On `Aborted`: read again, stop
  if the uid changed, otherwise retry with exponential backoff and jitter until the
  timeout.
- **Deletes** send the uid only. `NotFound` is success. After `Aborted` the object
  is read again; another uid means ours is already gone, which is success, and the
  other object is left alone.
- **`NotFound` on read** removes the resource. `PermissionDenied` and
  `Unavailable` never do. The server checks permissions before existence, so a
  missing role cannot look like a missing object.
- **`Unavailable`** is retried for reads and guarded updates. A create is not
  retried, because it may have succeeded: the error says so.
- The server ends every call after 10 minutes (`maxRPCDeadline`). Longer
  `timeouts` only help where the provider polls or retries.
- Errors contain the resource type, `atespace/name`, the gRPC code and the
  server's message.

Default timeouts: 10 minutes for creating a template and for updating or deleting an
actor, 5 minutes for the rest. They are meant to end before the time limit of
whatever runs OpenTofu, so that errors are reported and state is saved.

## Tests

- **In-process server**: a gRPC server with TLS in the test binary that follows
  the rules cited here: versions, uids, required preconditions, immutability,
  defaults, unknown-field rejection, actor states, borrowed snapshots, cascade
  delete of policies. Upstream's server is under `internal/` and cannot be
  imported, so this is a reimplementation and can be wrong in the same way as this
  document. The kind job is the check on that.
- **Acceptance tests** with OpenTofu 1.13 and 1.12, the current and the previous
  minor version. Besides the normal life of every resource: template deletion while in
  use and with a borrowed snapshot, a changed server default, unknown fields in a
  rule, an actor resumed between suspend and update, a crashed actor, and a refused
  template change in one state while the policy is repaired from another.
- **kind job**: upstream runs its own kind tests on GitHub's free `ubuntu-latest`
  runners, so ours should fit too. It checks out Substrate at `v1.1.0`, follows the
  quickstart (gVisor), and creates, changes and deletes every resource. It
  installs the release's published images, and builds only the counter demo's.

## Repository

- Documentation is generated with tfplugindocs. Releases are built with goreleaser
  and GPG-signed, from a `release` environment.
- Release notes are generated by GitHub from the titles of the pull requests merged
  since the previous version.
- Actions are pinned by commit. Dependabot updates them, and the Go modules with
  the Substrate client in a group of its own.
- Builds for linux and darwin, each amd64 and arm64.
- `contents: write` only in the release job.

**Documentation generator.** tfplugindocs strips the provider name from resource
names to find templates, examples and output files. With the repository's name it
would look for `agent-substrate_actor` and write `docs/resources/substrate_actor.md`.
Running it with `--provider-name substrate` avoids this. `hack/docs.sh` does that, and CI
checks the result.

**Go module.** `go.ate.dev/substrate` is one large module, but importing only
`api/ateapi/v1` adds just grpc, protobuf and `golang.org/x`; no Kubernetes code.
It needs Go 1.27. It is Apache-2.0, which is compatible with MPL-2.0.
