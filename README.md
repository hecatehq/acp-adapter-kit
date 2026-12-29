# ACP Adapter Kit

Go building blocks for ACP adapters that wrap external coding-agent CLIs.

This module intentionally contains provider-neutral pieces only:

- local ACP JSON-RPC server transport;
- provider-neutral Cobra command scaffolding for ACP adapters;
- command-backed ACP session scaffolding for adapters that invoke a local CLI
  per prompt;
- provider-neutral, asynchronous provider-command discovery for adapters that
  can query a live command catalog;
- runtime JSON-RPC client and cancellation plumbing;
- ACP runtime request/result helpers for sessions, config, MCP, auth, and
  terminal callbacks;
- runtime bridge and host scaffolding;
- process launching and bounded output capture;
- provider-neutral doctor command runner support;
- fake runtime and protocol test utilities;
- reusable live ACP test client utilities for opt-in integration smoke tests,
  including auto-allow, auto-reject, and auto-cancel permission responses;
- reusable stdio MCP echo-server fixture for adapter smoke tests;
- reusable adapter conformance assertions for provider-neutral initialize,
  capability, auth, session selector, and available-command checks.

Adapter repositories should keep provider-specific behavior local, including
binary names, capabilities, environment allowlists, doctor wording, launch
defaults, README copy, release workflows, and vendor-specific ACP quirks.

Process-backed runtime launches use explicit environment policies. Adapter
repos should pass only the provider-specific runtime variables they intend the
child runtime to see; the kit does not inherit the parent environment by
default.

Embedded hosts can construct `commandbridge.ProcessRunner` with a host-owned
base environment. That constructor always treats its input as authoritative;
nil or empty means inherit nothing, so provider subprocesses cannot recover
secrets from the host process. At the lower-level process API, a nil base keeps
the standalone adapter's normal system-environment behavior.

Adapters have two runtime integration paths:

- `runtimehost` / `runtimebridge` proxy an explicit child ACP runtime process.
- `commandbridge` owns lightweight ACP sessions in Go and invokes a configured
  local command for each prompt, emitting a generic `tool_call` activity around
  the command, forwarding stdout as assistant text, cancelling the process when
  ACP `session/cancel` arrives, dropping stream chunks delivered after
  cancellation, supporting in-memory `session/load`, `session/resume`, and
  `session/fork`, returning command-backed session list metadata, treating ACP
  `session/close` as active-work cancellation plus in-memory session cleanup,
  publishing `config_option_update` notifications after config changes,
  publishing `session_info_update` notifications when transcript metadata
  changes, translating structured command streams into ACP updates when a
  parser is configured, requesting ACP tool permissions from parsed stream
  events before continuing (with cancellation abandoning the pending request,
  best-effort notifying through a bounded writer queue, and discarding any late
  client response), optionally mapping provider-specific missing native
  conversation failures to a typed `native_session_missing` prompt-error
  discriminator, and optionally prepending a bounded transcript prelude to
  later prompt commands. Prompt command arguments are redacted from ACP tool
  activity so user prompts, attachment names, and prompt-scoped paths are not
  persisted as `rawInput`.
  The host decides whether replacing that missing native conversation is safe;
  the kit never retries a prompt. The classifier runs only for a non-zero
  process exit; adapters must also reject partial or truncated output and bind
  provider-specific failures to the exact native session. Adapters for CLIs
  with native session ids may opt into adopting unknown `session/load` or
  `session/resume` ids so the provider command can continue a session known to
  the host after an adapter process restart. Command-backed adapters can also
  advertise ACP
  `session/delete` as destructive in-memory session cleanup, advertise ACP
  `authMethods`, run a fixed-argv native login command for `authenticate`, and
  advertise/run ACP `logout` when the provider CLI supports ending local auth.
  Command subprocesses run in an owned Unix process group or Windows
  kill-on-close Job Object, so cancellation terminates descendants before the
  runtime returns; inherited pipe drain is bounded on every platform.
  Resource-link prompt blocks are rendered as explicit attachment name, MIME
  type, and URI text so command-backed CLIs can consume host-staged file and
  image paths without claiming unsupported inline ACP content. Bounded
  transcripts retain only attachment metadata; ephemeral paths are removed
  from both user and assistant history and never replayed after the originating
  command.

### Provider command discovery

`commandbridge.Spec.Commands` is an optional immediate bootstrap snapshot for
hosts that benefit from command completion before a provider has answered. An
adapter with an authoritative provider command inventory can also set
`DiscoverCommands`. The bridge then launches that provider-owned discovery
exchange asynchronously through a `CommandStarter`, with a bounded context and
the same fixed-argv binary and environment boundary used for prompts. A
host-owned base environment requires the provider command to have already been
bound to an absolute path; discovery never consults a broader parent `PATH`.
Its result is an ACP `available_commands_update` replacement snapshot: it is
not merged with, filtered by, or constrained to the bootstrap list. This lets
an adapter publish provider-installed commands, aliases, and skills without
duplicating the provider's catalog in Go.

Discovery is re-run after session creation, load, resume, fork, configuration
or mode changes, successful auth-state changes, and successful prompts. A
later lifecycle change cancels and supersedes an older discovery; close, delete,
and ACP transport shutdown cancel it as well. An empty authoritative result is
sent explicitly so a host can clear stale bootstrap commands. Discovery errors
are non-fatal and must not be surfaced as prompt or session failures. Provider
callbacks receive a minimized `CommandDiscoverySession` containing only the
session id, working directory, additional directories, selected config, and
mode—not MCP server environment values, headers, or metadata. Adapters should
parse only the command metadata they need and avoid logging or persisting
unrelated runtime output.

Command snapshots are optional transport notifications. The bridge serializes
them through one bounded publisher worker per ACP bridge, so a pathological
blocking output writer cannot create one blocked goroutine per session. Go
cannot forcibly interrupt an arbitrary `io.Writer`; an embedding that owns
paired ACP pipes must close the output side when its peer closes so an in-flight
write returns. Until that happens, newer snapshots coalesce and session close,
delete, discovery cancellation, and server shutdown continue without waiting
for the optional publication.

### Command-backed rich prompt inputs

Before `commandbridge` invokes `BuildPrompt`, it prepares ACP rich inputs in a
private directory created for that prompt:

- local `file:` resource links are copied without granting the command access
  to the source parent directory;
- base64 image/audio data and embedded-resource blobs are decoded into private
  local files;
- embedded-resource text remains inline and is labeled with JSON-escaped name,
  media type, and safe non-local URI metadata; local `file:` identifiers are
  omitted;
- non-file resource links remain ordered references and are never fetched by
  the kit.

Only absolute local URIs that resolve directly to non-symlink regular files are
accepted. Traversal segments, remote `file:` hosts, directories, devices,
symlinks, and reparse points fail closed. Rich file preparation is supported on
Darwin, Linux, and Windows. On Darwin and Linux, every canonical temporary-parent
ancestor must be owned by the process user or root; a directory writable by
another principal must be sticky and extended/POSIX ACLs must be absent. The
mount must also be local: Darwin requires `MNT_LOCAL`, while Linux accepts only
ext-family, XFS, Btrfs, tmpfs, overlay, ramfs, and F2FS filesystem types. NFS,
SMB/CIFS, FUSE, and all other filesystems—including ZFS, AUFS, eCryptfs, and
9p—fail closed even when their POSIX ACL xattrs appear absent. Configure
`Spec.PromptResourceTempDir` on an allowlisted local filesystem when the default
temporary directory does not qualify. The stage is private while being
populated (`0700`), its files are read-only (`0400`), and the completed
directory is read/execute-only (`0500`) while the command runs. Inherited ACLs
are stripped from the private stage and files and then verified through retained
handles. On Windows, the temporary parent must be on a local drive and every
ancestor must be a non-reparse directory with a trusted owner. Retained ancestor
handles deny delete sharing, and validation rejects untrusted grants of direct
delete, delete-child, DACL/owner mutation, or full-control rights. Preparation
atomically creates each private directory with a protected, inheritable DACL
containing only the current process user and SYSTEM; the kit reads the directory
DACL back, creates each empty child with an explicit current-user owner and
protected user-plus-SYSTEM DACL, verifies it before writing bytes, and fails
closed when the filesystem cannot enforce either. Other platforms reject
rich file preparation rather than relying on weaker filesystem semantics.

The cloned `Session` passed to `BuildPrompt` contains the stage as one
additional directory; persistent session state never does. Exact stage cleanup
is attempted after success, builder or process failure, and cancellation.
Cleanup uses retained directory identities and deletes only exact stage
entries; it does not recursively delete through a re-resolved stage path.
Cleanup must succeed before prompt counts or transcript state are updated. The
kit makes a bounded retry when exact cleanup fails; a persistent failure
changes the prompt result to an error, closes every retained identity handle,
and leaves any protected remnant for manual removal after the adapter process
exits. These controls limit inherited or untrusted-principal access
and accidental path replacement; they are not sandbox isolation from another
process running as the adapter's OS user, which can inspect a discovered path
or change owner-controlled modes and DACLs. Exact private paths and file URIs
are scrubbed from builder errors, command output, tool activity, final RPC
errors, and recorded transcripts, including ordinary stream chunk boundaries.
This is path-alias hygiene, not DLP against the selected agent deliberately
transforming or segmenting an alias: short or pathless fragments are not
guaranteed to be removed. User-provided attachment display names and standalone
display-name-derived staged filenames remain intentional prompt metadata.

Preparation defaults to at most 4 files, 5 MiB per file, and 12 MiB total.
Adapters can lower or raise those provider-neutral bounds with
`Spec.PromptResourceLimits` and can select the parent directory with
`Spec.PromptResourceTempDir`, which must be an absolute trusted local directory
meeting the platform rules above when set.

Prompt builders can call `commandbridge.PreparedPromptInputs` for an ordered,
typed view with exact private paths and preserved link metadata when a provider
needs flags such as an image argument. Materialized images and embedded blobs
also expose safe non-local source metadata as `OriginalURI`; source-local file
URIs are never exposed. `commandbridge.RequirePromptText`
renders a fixed, JSON-escaped manifest for command-backed CLIs and returns an
actionable error for any raw, unprepared, malformed, or unsupported block. The
legacy `PromptText` helper returns an empty string on that validation failure
and should not be used when the builder can propagate an error. When transcript
inclusion is enabled, a history-only prelude is inserted before the current
turn while every current text and rich block remains in its original order.
Only ordinary ACP text blocks enter history; attachment bodies and
rich-resource text are excluded.

`runtimeacp.EmbeddedResource.Kind` preserves whether an empty required ACP
union value was `text` or `blob`; non-empty legacy struct literals continue to
infer the variant. Rich prompt inputs shipped in `v0.2.0`; `v0.3.0` added the
provider-neutral command-discovery lifecycle. `v0.3.1` corrects
`available_commands_update` input hints to the standard ACP unstructured input
shape (`{"hint":"..."}`) and always emits the required command description
field.

Keep provider-specific command arguments, model lists, reasoning options, and
auth guidance in the adapter repositories.

## Go SDK compatibility

The kit uses ACP Go SDK v0.20.0 for protocol constants and wire parity tests.
`acp.RPCError` is now a kit type, not an alias of `sdk.RequestError`. Its
JSON fields and `Data any` are unchanged. Return `*acp.RPCError` from kit
handlers. To pass an error to an SDK handler, use
`sdk.NewRequestError(err.Code, err.Message, err.Data)`.

For MCP over ACP, use `ServerID` on server declarations and `ServerID` with
`RequestID` on messages. The older `ID` and `ConnectionID` fields remain
available for legacy peers. Use one addressing scheme per peer; the kit
does not translate between them.

## Experimental ACP v2

The kit provides `acp.NegotiateProtocolVersion` for initialization handlers
preparing explicit version-specific implementations. It selects the highest
implemented version at or below the requested version and returns ACP error
`-32022` with `requested` and `supported` data when none exists. Malformed
or missing versions return `-32602`.

The helper follows the initialization contract in
[ACP v2 beta.9](https://github.com/agentclientprotocol/agent-client-protocol/tree/schema-v2.0.0-beta.9/docs/protocol/v2).
Call it before validating the selected version's identity and capability fields.
Only list versions whose handlers the endpoint implements. Bind the selected
version to the connection before dispatching session methods.

### Connection routing and v2 initialization

`acp.NewProtocolRouter` binds a version-specific implementation to each
connection. Factories create isolated implementations for initial and repeated
initialization. A failed repeat preserves the previous successful selection.
The connection accepts repeated initialization until its first other request.

`acp/v2.NewImplementation` supplies v2's `info`, `capabilities`, and
`authMethods` initialization shapes. It validates required client identity for
v2 requests and ignores fields it cannot parse from newer protocol versions.
Capability and metadata objects preserve opaque extension values. Handlers own
the interpretation of capability support markers.

For an initialization-only endpoint:

```go
router := acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{
    1: func() *acp.Server {
        return acp.NewServer(acp.AdapterInfo{Name: "example", Version: "dev"})
    },
    2: func() *acp.Server {
        return v2.NewImplementation(v2.Implementation{
            Name: "example", Version: "dev",
        }, nil)
    },
})
err := router.Serve(os.Stdin, os.Stdout)
```

The example imports `github.com/hecatehq/acp-adapter-kit/acp` and
`github.com/hecatehq/acp-adapter-kit/acp/v2`. Add methods and notifications with
the existing `acp.WithMethod`, `acp.WithConcurrentMethod`, and
`acp.WithNotification` options on the selected implementation.
Initialization advertises only the capabilities returned by its typed handler.
A non-empty `authMethods` requires both `auth/login` and `auth/logout`.

The router rejects requests and ignores notifications before initialization.
Subsequent v2 requests dispatch only explicitly registered methods. Ordered
method queues, concurrent cancellation, outbound request IDs, and the 1 MiB
message cap run through the native transport.

### V2 sessions and foreground work

`v2.NewSessionManager` provides the baseline `session/new`, `session/list`,
`session/resume`, `session/close`, `session/prompt`, and `session/cancel` APIs.
Create the manager outside the connection factory so sessions survive
reconnects within the process:

```go
sessions, err := v2.NewSessionManager(func(ctx context.Context, prompt v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
    if err := ctx.Err(); err != nil {
        return "", nil
    }
    if err := turn.Text("Accepted your message."); err != nil {
        return "", &acp.RPCError{Code: -32603, Message: "Unable to deliver output"}
    }
    return "end_turn", nil
})
if err != nil {
    return err
}
router := acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{
    2: func() *acp.Server {
        return sessions.NewImplementation(v2.Implementation{Name: "example", Version: "dev"})
    },
})
return router.Serve(os.Stdin, os.Stdout)
```

The example imports `context`, `os`, `acp`, and `acp/v2`.
Session setup validates absolute working directories, replaces additional
roots and MCP settings on resume, and rejects unsupported MCP transports and
system prompts. Baseline prompts accept text and resource links. Set the
image, audio and embedded-context options only when the handler can consume
them. The system prompt options accept text blocks in append mode and,
when explicitly enabled, override mode. They are separate from prompt
content. Select options can have flat or grouped choices. Unknown initial
configuration IDs are ignored when the value has a valid shape.

Clients can set a title on an active or closed session. Deletion stops
foreground work, drains listed background work on the owning connection,
and removes the whole tree from in-memory history. An optional OnDelete
callback releases the host mapping. The host still owns any external records.

A host with durable native IDs can implement `v2.SessionBindings` and set
`SessionOptions.Bindings`. Reserve a unique ID on creation, verify the ID and
cleaned absolute workspace on resume, and forget the binding on deletion.
These callbacks run under the manager lock. Keep them short and do not call
back into the manager. A failed deletion leaves the session attached,
although a running turn may already have received cancellation.
Only the root identity survives restart. A restored session starts with fresh
settings and no retained updates, insertion keys, or credentials. Clients must
supply their desired settings and must not automatically retry uncertain work.
A resume sends current metadata even when the session has no title.

A successful prompt response reports insertion with a stable `messageId`.
Foreground completion is a separate idle `state_update`. Foreground processing of inserted inputs is sequential. Insertion keys are private,
session-scoped, and retained with their messages. Retries return the original
insertion ID. A prompt cancelled before insertion leaves its key available for retry.

Handlers must honor their context and finish owned work before returning.
`Turn.Text` emits agent-message chunks with a stable ID;
`Turn.SetState` reports `running` or `requires_action`.
The manager emits idle only after foreground work and cleanup finish.
Cancellation fences prompts at receipt time, cancels existing foreground work,
and accepts later submissions immediately. Their work starts after the
cancelled idle boundary. Close waits
for cleanup and prevents subsequent updates to that connection's closed
session. Connection shutdown also cancels and drains accepted work.

Resume supports no replay or `replayFrom: {"type":"start"}`. Full replay sends
retained message and tool snapshots, exactly one `replay_complete`, and current state
before the response. Live updates and replay are serialized per session.
One connection can own a session at a time; close or disconnect permits a
different connection to resume it.

Use `Turn.EndMessage` for an explicit boundary between assistant messages.
The command bridge does this across tool and permission events so progress
and the final answer have distinct IDs during streaming and replay. When an
operator stops a single invocation through the underlying runtime, return
`"cancelled", nil` after it drains. Queued inputs remain eligible to run.
Report internal timeouts and failures with a non-nil RPC error.

Retention lasts for the manager's lifetime. The host enforces execution and
workspace policies. Configure CheckReady to verify prerequisites at
initialization. Commands in setup responses are complete snapshots. A
DiscoverCommands callback can refresh them after setup, changes to
configuration or authentication, and successful prompts. It receives
workspace and configuration data without MCP credentials or transcript
content and must drain when its context is cancelled.

### V2 tools and permissions

`Turn.ToolCall` emits v2 upserts using SDK `PatchSet` and `PatchNull` values.
Unset patches preserve fields, null resets defaults, and values replace fields;
`_meta` merges top-level keys, with null deleting a key. `Turn.ToolContent`
appends one item, creating a default tool when first seen. Content snapshots
retain v2 structured diffs and opaque future variants for replay. Tool IDs belong
to one invocation and cannot be reused by later invocations. Final statuses
cannot change; handlers must explicitly report successful tools as `completed`.
Unfinished tools become `failed` when the handler returns, or `cancelled` when
foreground work is cancelled, before idle is emitted.

`Turn.RequestPermission` accepts a title, optional description, explicit options,
and either a typed tool-call patch or an opaque command/future subject. A tool
subject updates the retained tool before the request. The returned decision
approves only a selected, offered `allow_once` or `allow_always` kind. Reject,
unknown, malformed, and cancelled outcomes deny; transport and RPC errors return
an error and never approve. Callers must check both the error and `Allowed` before
performing the operation. Callers offering `*_always` own remembering the
choice and its scope; the manager does not automatically grant future requests.

Pending foreground permission waits report `requires_action`; all must settle
before automatic `running` resumes. A manual `requires_action` remains until
`Turn.SetState("running")`. Cancellation, close, and handler return cancel and
drain pending requests without waiting for client replies. Late responses cannot
authorize ended work. Permission requests are never replayed. Full tool replay
resets metadata before restoring it, preventing deleted keys from surviving on
clients with older snapshots.

Turn.CancellableTool and Turn.StartTerminal advertise cancellation only with
a process-specific stop function. The caller reports the eventual status and
drains the operation. Use RequestPermissionContext when the operation has
a shorter lifetime than the turn. Terminal snapshots preserve arbitrary bytes
and optional dimensions. Terminals accept no client input or resize requests.

### V2 activity, background work and children

Use Turn.Thought for provider-reported reasoning, Turn.Usage for context
counters, Plan or MarkdownPlan for a replaceable plan, and RemovePlan to
withdraw it. Compaction and CompactionChunk retain a summary. Notices are
live only. Replay restores current snapshots in timeline order, resets long
messages before replaying chunks, and sends current usage after replay.

The transport limits frames to 1 MiB. Long user text and child instructions
stream under stable message IDs. The prompt handler receives the original input
blocks. Tool content and compaction summaries replay as bounded chunks when
their combined snapshots grow large. Supply individual tool items and summary
blocks that fit in a frame. The kit rejects indivisible oversized blocks before
retaining them.

BackgroundTool, BackgroundTerminal and BackgroundSubagent register independent
work on a root session. Their callbacks must honor cancellation and finish
cleanup before returning. Each operation appears in the background list until
it finishes. Session cancellation covers foreground work. Close, delete and
disconnect drain both kinds of work.

Subagent runs a foreground delegation. Its child turn can delegate further.
The parent announces each child before its first session-directed message.
Child messages, tools, permissions and cancellation use the child's own ID.
Full parent replay includes one replay marker per announced session. Clients
cannot prompt, reattach, rename or delete children independently.

### V2 authentication and elicitation

Configure Authentication with paired agent login and logout callbacks and
optional coarse status reporting. Failed login and cancelled login have
distinct protocol errors. The bridge never returns the login command's
output or personal account details. Authenticated snapshots report one active
credential with the fixed label `Default credential`. Status changes replace
the previous snapshot.

Turn.Elicit and LoginWithInteraction gate form and URL requests on the
receiving client's explicit mode support. Forms are for non-sensitive fields.
Validate application-specific constraints in the Validate callback. URL
mode requires HTTPS and an out-of-band Wait function. The host must bind
the interaction to the verified account, the original connection and a
single-use challenge. Never put secrets or personal data in URLs. Opening
a URL alone cannot establish success. Completion goes to the requesting
connection only. Pending questions are cancelled and drained before close.

## Verification

Run the kit test suite with:

```sh
go test ./...
go vet ./...
go test -race ./...
```

The Linux job runs the pinned [upstream ACP compatibility suite](https://github.com/agentclientprotocol/acp-tck)
against the real stdio router and command bridge with an in-memory runner.
It checks the v2 verdict and fails on individual failures, including advisory
ones. Optional cases may be skipped. To reproduce the run with uv installed:

```sh
TMPDIR="$(mktemp -d)"
go build -o "$TMPDIR/tck-agent" ./testdata/tckagent
uvx --from git+https://github.com/agentclientprotocol/acp-tck@9ac481c8f418471fe53cc3305990cba219f8345c acp-tck \
  --protocol-version 2 -- "$TMPDIR/tck-agent"
```

The Linux job also checks a synthetic session against the
[beta.9 JSON Schema](https://raw.githubusercontent.com/agentclientprotocol/agent-client-protocol/5ae7a2a51d74f0856c2d4264db21bd23ef3c93fd/schema/v2/schema.json).
It exercises every entry in the published method table and every named session
update variant. To reproduce it locally, download that file and run the test
with its absolute path. The test verifies the file checksum before compiling
the schema. It uses no real provider or credentials.

```sh
ACP_V2_SCHEMA=/path/to/schema.json go test -count=1 -race -run '^TestPublishedV2Schema$' ./acp/v2
```

CI runs the complete suite natively on macOS and Windows as well as the Linux
formatting, vet, test, and race jobs. This exercises Darwin ACL removal and
readback plus Windows DACL, reparse-point, and exact-handle cleanup behavior on
their native platforms.

### Experimental v2 runtime proxy

Use `--experimental-acp-v2 --runtime-binary /absolute/path/to/peer`
with `--runtime-workdir /absolute/path/to/workspace` and any required
`--runtime-arg` values to connect directly to a trusted ACP implementation.
Enable v2 on that runtime as needed. Its own version, identity, capabilities
and authentication methods reach the client. A v1 selection stays v1.
Without the experimental flag, the existing v1 runtime bridge is unchanged.

The runtime starts on the first well-formed initialization attempt, under the
adapter's environment allowlist. It receives the client's ACP messages,
including prompt, approval and MCP parameters. Use only a trusted runtime.
The proxy validates JSON-RPC envelopes and the selected version, limits
messages to 1 MiB in both directions and keeps request IDs end to end.
Each side owns its own IDs, including for `$/cancel_request`.
The two directions stay live after prompt acknowledgment and while idle.
A broken runtime ends the connection without retrying a prompt or falling
back to the built-in command. On client EOF, the proxy closes runtime stdin
and gives it up to two seconds to drain before termination.

### Experimental command-backed v2 integration

`commandbridge.NewProtocolServer(info, spec)` serves stable v1 and experimental
v2 through per-connection negotiation. A native command CLI can set
`adaptercli.Spec.NegotiateCommand` to enable this by default. Existing
embedders keep their v1 behavior until they opt in. An explicit
`--experimental-acp-v2=false` forces the v1 command bridge. The default
for a separately configured runtime remains the v1 bridge.

V2 reuses fixed process runners, provider parsers, prompt resource staging,
identity verification, redaction, and transcript limits. Provider-native IDs
normally come from the spec's ID factory and remain distinct from ACP IDs.
Setting `commandbridge.Spec.V2Bindings` exposes the provider's durable ID as
the ACP ID. Restored commands receive `Session.Adopted` before their first
launch. A classified command failure reports only its kind with the idle
error, without retrying an accepted prompt.
Tool IDs are scoped to each insertion. Provider permission choices are limited
to one operation because stream events do not define a remembered scope.
Permission rejection stops the stream;
foreground cancellation drains the provider before idle. Legacy parser diffs
become v2 structured changes, retaining original data in opaque metadata.

The command bridge keeps session state in memory. It reuses provider command
catalogs, discovery, login, logout, optional status probes, and parser events
for usage, thought and plan updates. The wrapper tool and its terminal stop
the same invocation. Only the wrapper advertises a tool stop because the
runner cannot stop an individual nested provider operation. The bridge
does not invent background activity or child sessions. Native identity
validation and execution defaults remain in the adapter.

The experimental command path advertises stdio MCP (absolute executables),
HTTP MCP when the adapter supports it, and session options. New/resume responses
return complete config lists. Initial values are validated before installation;
unknown or inapplicable initial values are ignored, while invalid explicit
changes fail without mutation. Changes affect the next provider invocation.
Resume replaces the entire client-provided MCP set; omission removes it. MCP
secrets are not included in session history, replay, or list results.

Agent-owned foreground terminals publish bounded byte streams and replayable
snapshots. The command wrapper's display stream contains rendered output, never
the provider's raw JSON event protocol. Terminal cancellation stops that provider
invocation, reports cancelled work, and leaves the session available for later
inputs. Prompt attachment bodies and temporary paths stay out of user-message replay.
The CLI owns foreground execution and lifetime. It exposes no client-side
command-execution RPC.
