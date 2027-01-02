# Project system definitions

Each project has one current `agentsystem/v1alpha1` definition. The existing project, agents, template links, effective app grants and capability bindings remain authoritative. Server assigns stable agent keys, projects portable fields into a document and retains additional declarations in versioned snapshots.

## Try it

[Test work items](work-tutorial.md) starts with an immediate draft. Follow assignments through Inbox questions, independent tool decisions, scheduled starts and recurring work with saved access.

No app installation is required. With editor access, open **Work → New work**, give the item a title and select **Create work**. You can leave it unassigned, attach a brief, set a deadline and complete it yourself. This path requires no model, agent or chat. Assign it later to hand it to an agent. A stopped agent receives the handoff when it starts.

With a model provider connected, open **Chat** and ask Helper to create an agent. Review the draft, edit its name or instructions, then choose **Create and start agent**. Helper reports the outcome in Chat. No messaging app is required.

To track a message from the dashboard agent widget, choose **Track as work**. The item keeps the original instructions, files and agent without resending the prompt. Use **Open work** in the widget to inspect the result and history, or **Open chat** in Work to return to the exchange. A tracked item stays open until someone finishes or cancels it.

Open **Inbox** for questions, decisions, team updates, completed work and problems. A person with viewer access can answer questions addressed to them without access to the project work list. Editors can inspect requests. Only the addressed person or project owner can answer. Refresh after a disconnection if a change has not appeared yet.

Create an agent under **Agents**, give it a name, instructions and a model, then start it. On **Dashboard → Live team → History → Live input and executions**, select the agent and send a message. **Testing → Scenarios** lets you exercise an agent or team in isolation. For model runs, leave scripted steps empty and choose **Core + mock tools** in **Testing → Runs**.

For teamwork, open an agent’s **Communication** tab to grant explicit routes. Keep **Specialist proposals → Use project policy** unless you want to limit this parent. Reusable templates under **Settings → Agent system → Agent templates** are optional. Proposal restrictions can be updated while the agent runs. **Testing → Changes → Versions → Propose a specialist** accepts an approved template or original instructions, a name and a reason. Server enforces the same limits and approvals used for Helper proposals.

Use **Settings → Agent system** to inspect or export a definition. The dashboard shares a draft across settings, agents, tests and proposals. **Testing → Evaluations** manages schedules and thresholds. Review proposals and deployments under **Changes**.

The CLI reads the active Apteva config, including `APTEVA_HOME`. With an existing project selected, use the following commands.

```sh
apteva system export > team.agents.yaml
apteva system validate team.agents.yaml
apteva system diff team.agents.yaml
apteva system apply team.agents.yaml --yes
apteva system versions
apteva system export --revision 2 --json
apteva system restore 2
apteva system restore 2 --yes
```

Pass `--project ID` to select another project. Both `apply` and `restore` default to preview. The CLI requests a fresh preview during `--yes` and submits it if unblocked. To create a project from a dependency-free definition, run `apteva system apply team.agents.yaml --new "Test team" --yes`. Creating a project and applying a definition are separate calls. The new name is preserved. If validation or dependency resolution fails, the empty project remains available for setup. Check the document name before retrying against an existing project.

## What changes

- Project name and description, agent names, instructions, mode, proactivity, model selection, reasoning, supported attachments and app permissions can be applied. An omitted model uses local defaults. Template defaults expand into concrete settings. A linked native template exports a fixed version. Manage native template links in Agents.
- Project agents use stable keys even when renamed. Helper, environment agents, private app bindings, custom MCP settings, channel configuration, provider credentials and runtime data stay local. Review free text before sharing exports. Instructions, names, descriptions and permission resources are copied as authored.
- Each imported attachment must resolve unambiguously to an available local app or an authorized connection with an existing MCP bridge in the specified scope. The importer does not install apps, create credentials or enable new bridges. Per-agent app rules use the existing grants machinery. Apps must support permission enforcement. An operation-only grant is rejected if the adapter cannot enforce it.
- Explicit recipients, interfaces, groups and communication rules govern native routing. Specialist proposals enforce the parent’s creation rules. Apps still enforce their own operation approvals. Existing app grants and project roles remain in effect. See [Communication](#communication).
- New agents remain stopped. Stop affected agents before changing their configuration. An import or restore that omits an existing agent is blocked. Delete unwanted agents separately after review. Restoring a deleted agent creates a new local agent with its former portable key. It cannot restore chat history, files or runtime identity.

## API

The project definition is a projection of the existing agents and project settings. Ordinary agent commands and atomic team changes share the same agent writes, bindings, grants and configuration defaults. Use an ordinary agent command for a single immediate change. Use a project plan for a reviewed change, a multi-agent transaction, or a rollback. A new team member starts stopped and receives only the declared capabilities. Simulation creates isolated environment identities.

For old MCP clients, `system_validate`, `system_simulation_trace` and `system_proposal_compare` remain callable. New clients use `system_diff`, `system_simulation_get` and `system_proposal_get`. The legacy `system_proposal_apply` name only requests review.

All routes start with `/api/projects/{id}/system`. Authentication and project membership are required. Editors and owners may inspect, validate and preview. Applying requires an owner or platform administrator. The project-scoped Helper can inspect and propose via `system_get`, `system_versions` and `system_diff`. It can propose a rollback and request owner approval for deployment. See [Verified versions](#verified-versions).

| Method | Suffix | Result |
| --- | --- | --- |
| GET | base path | Current revision, definition, YAML and warnings |
| GET | `/versions` | Newest first with time, author and reason |
| GET | `/versions/{n}` | One historical snapshot |
| POST | `/validate` or `/diff` | Change list, problems, warnings, `can_apply`, `base` and `plan` |
| POST | `/apply` | Applied snapshot, or current snapshot for an unchanged definition |

Send one of `{"document":"..."}` or `{"restore":2}` to preview. Use `"keep_project_name":true` to retain the target name. For apply, resend the same request with the returned `base` revision and `plan` digest. A malformed document returns HTTP 400. A preview with problems cannot apply. A changed project, proposal or resolved plan can return 409 and requires another preview. The server independently checks access on every request.

The Go operator client lives in `github.com/apteva/app-sdk/agentsystem`. Supply an authenticated HTTP transport. The SDK does not give app sidecars operator credentials.

## Persistence and testing

`system_refs` maps agent rows to document keys. `system_mcp_index` records local bridge IDs during attachment reconciliation. `system_revisions` holds project-scoped snapshots. A project inspection can initialize or reconcile this history. Native edits trigger best-effort capture. Subsequent reads reconcile current state if capture was missed. Identical projections reuse the revision. An apply uses a database transaction, ordered agent configuration locks and rollback of modified stopped-agent files on ordinary write failure. A successful restore appends a revision.

Run `GOWORK=off go test -short -run TestProjectSystem .` from Server. To include the CLI acceptance test, set `APTEVA_SYSTEM_TEST_CLI` to the absolute path of a freshly built CLI. The test uses a temporary database, test API key, temporary CLI home and a loopback HTTP listener.


## Communication

Server supplies the native communication tools to regular project agents at startup and adoption. Start the intended recipient. Directed peer communication is denied unless permission is granted. No optional apps are required. Live messages and scenario inputs must specify exactly one agent or interface. Old revisions are read without changing their stored bytes. Only previously implicit scenario destinations inherit the former default during import.

Inspect routes under **Settings → Agent system**. In **Live team → History → Live input and executions**, choose an agent or named interface. **Send input** delivers real work to a running agent. Expand a history row to see the messages, outcomes, revision and correlated tool calls. The Live Team widget uses the same trace in **History → Related events → Inspect execution**. Project editors and owners have access to full traces.

### Example

```yaml
apiVersion: agentsystem/v1alpha1
kind: System
name: Office
interfaces:
  inbox: {agent: manager, type: conversation}
agents:
  manager:
    instructions: Delegate file requests to files. Verify its answer before replying to the original input.
    communication: {delegate: [files]}
  files:
    instructions: List project files on request and reply with the result.
    capabilities: [documents]
capabilities:
  documents: {}
bindings:
  capabilities:
    documents: {type: app, name: storage, scope: project}
policies: {communication: deny}
```

Install Storage in the project for this example. Start both agents. Ask Helper in a conversation bound to that project to send “List project files” to `inbox` and check the returned trace. Manager can delegate to `files`. Only `files` gets Storage. If Files asks which folder to check, Manager replies to the question ID. Files still owes the list. Files replies to the work ID to submit the result, then Manager answers the original input. Use `parent_id` to keep these exchanges in the same trace.

### Work, messages and decisions

Open **Work → New work**, enter a title and optional instructions, then choose an agent or leave the item unassigned. Expand an item to inspect progress and history. Use its **⋯** menu to assign it, change its deadline or mark it done with a result. Cancellation needs a reason. Select **History** to reopen a finished item with an explanation and optionally a different agent. An app that created work expects one answer from the chosen agent. To change that assignment, cancel the item and start again in the app.

A delegation or a titled input creates work. An agent can also record a commitment made in chat with `system_work_update` and action `accept`. This creates no extra message. An item's ID survives assignment and reopening. A related message carries `work_id`, and its delivery status stays separate from the work status. A settled turn can leave work open. A question can leave it waiting. Answering the question lets work continue. Submitting a result closes the work and preserves the earlier messages.

Server checks unanswered user questions, scheduled work with a title, delegated work and commitments made in chat. After an idle turn it reminds the agent, allowing time for delivery, active turns and outstanding dependencies. If the agent stays silent, Server reports the problem and still accepts a late answer. A deadline warning leaves work open. Agents can record an explicit wait and an optional wake time.

**Open** shows unfinished items and their latest progress. **Upcoming** lists timed runs and follow-ups in your local time zone, plus paused and event triggers. A deadline alone never schedules a run. **History** contains completed, failed and cancelled work. Filter by agent or add **Work** and **Upcoming** separately in Dashboard. The widgets link back to the same records.

Each new direct assignment has its own execution thread. Reply from the item or **Inbox**. The bell, Inbox and Work all address the same request. The answer returns to the worker without creating a General chat. A reassignment or reopening keeps the work ID and starts a fresh assignment. An old single-use decision cannot authorize that assignment. Work tracked from an existing chat retains its source context.

Open the waiting item to review its own questions and approval requests. Approving allows a single matching call with the same arguments and scope. A second call subject to mandatory approval requires a fresh decision. In Learn, an owner can separately review and save a permission for a declared read. Silence never grants permission. See **Recent approvals** in the agent’s permissions for decisions and when an approval was used.

[Test permissions and approvals](permissions-tutorial.md) covers the four approval choices, blocking, saved scopes, expiry, revocation and agent review. Agent access stores review rules in the existing capability permission set. A matching denial wins, followed by mandatory checks, then the approval preset. Importing an old definition cannot create or restore saved permissions. Revoke them before moving a definition to another project.

#### Choose when work begins

In **New work**, select an agent and choose a start. Only **Now** supports file attachments. A deadline sets the finish target.

| Start | What happens |
| --- | --- |
| Now | The agent receives the assignment immediately. Leave it unassigned to keep a brief in Open. Assigning that brief starts it. |
| Later | The project reserves one work ID when it saves the trigger. In Upcoming, expand it and select **Open work** to bookmark the item. |
| Recurring | Each occurrence creates a new item. The scheduler skips occurrences while the preceding item is open, including while it waits for an answer or approval. |
| On an event | Each matching event from the selected capability creates work. Delivery depends on the configured app or connection. |

For a one-time test, schedule **Venue** five minutes ahead. Set a deadline tomorrow. Restart the test agent and verify the same item under **Upcoming**. Use **⋯** to reschedule, pause or choose **Run now**. Starting early consumes the one-time occurrence. Answer the agent’s question from Inbox and check the same ID in History.

For a recurring test, set **Paris** to **Every minute**. Wait for one approval and leave it open through the next minute. Check **Last skipped** and pause the trigger. Approve once. Resume after completion, wait for a new item, then **Cancel trigger** and reject the second request. Removing a trigger cancels a pending one-time start or ends future repetitions. Already dispatched work continues.

Work uses the same project triggers as the agent system editor. For example, with a future start and an existing agent key, the following entries belong under `triggers` in the project definition.

```yaml
venue:
  agent: planner
  title: Venue
  message: Ask the owner for the venue and draft the invitation.
  schedule: {once: "2030-01-03T09:00:00+01:00"}
  due: "2030-01-03T12:00:00Z"
review:
  agent: planner
  title: Review
  message: Review outstanding invitations.
  schedule: {every: week, on: [monday], at: "09:00", timezone: Europe/Paris}
```

Include the time zone offset or Z in `once`. Use whole seconds. A trigger deadline requires a titled one-time start and must follow it. Keep the same trigger key when editing. A consumed entry stays in the definition so reapplying it cannot repeat the run. Use a new key for a new occurrence.

#### Try three assignments without Chat

Use a test project with a running Planner and only the read-only Weather lookup configured as in [Test permissions and approvals](permissions-tutorial.md). Require owner approval on every call, with human review and no saved allowance. Each assignment uses provider allowance.

In **Work → New work**, assign the following items to Planner before responding to any requests.

| Title | Instructions |
| --- | --- |
| Paris | Look up the current weather in Paris, France with the weather tool. Return the temperature in Celsius. |
| Madrid | Look up the current weather in Madrid, Spain with the weather tool. Return the temperature in Celsius. |
| Venue | Write an invitation for Friday. Ask the owner for the missing venue via an Inbox free-text question first. Wait for the answer. Do not send anything externally. |

Wait for three requests and restart Planner. Open Venue from Inbox and answer “Cedar Hall”. Reject Madrid and approve Paris. In **History**, confirm the invitation uses Cedar Hall and only Paris returned fresh weather. General chat should stay unchanged.

The optional live check in [work_flow.mjs](../testdata/work_flow.mjs) uses a temporary database and an operator-provided Codex test fixture. It restarts the server and agent, reloads both widgets, answers at phone width and checks the execution count. Set `SCHEDULES=1` for the one-time and recurring browser exercise with overlapping runs, approvals and restarts.

#### Client behavior

Use a fresh `key` per create or accept operation and reuse it for transport retries. A changed payload with the same key returns a conflict. To track an existing input, pass its `source_id` instead of an agent or new attachments. The input reports `tracked_work_id` and `work_status` separately from delivery. New operator messages and new standalone items accept `uploads` with `filename`, `mimeType` and base64 `data` for up to 10 files totaling 25 MiB.

Under `/api/projects/{id}/system`, use `GET /work?attention=1` for results and problems. Use `status=scheduled` for planned one-time items, `status=active` for open work or `status=history` for past work. Use `owner` for the numeric agent ID and `timed=1` for timed waits. Pass the previous page's `next` as `before` on work and approvals or as `after` on requests. The Go client offers `WorkPage`, `RequestsPage` and `ReceiveWithFiles`. Refetch after reconnecting and on `system.interaction`, `system.work` and `system.approval`. Event payloads are change notifications. Fetch the authorized record for details.

### Tools and access

| MCP operation | Behavior |
| --- | --- |
| `system_relationships` | Show the caller's outgoing routes and groups. Helper sees agent keys, routes and interfaces. |
| `system_send` | Send a one-way message to an agent, a group or `@owner`. Use the group name in `to` for fan-out. |
| `system_request` | Ask `to` for an asynchronous response. |
| `system_delegate` | Assign work to `to` and await an explicit outcome. |
| `system_work` | List open work requested by or assigned to the caller. Set `all` to include finished items. |
| `system_work_update` | Accept work, report progress, wait or resume. Requesters can assign, set deadlines, cancel and reopen work. |
| `system_reply` | Answer `parent_id` once with `outcome` set to `completed` or `failed`. The original sender and thread are resolved by Server. |
| `system_receive` | Helper sends external input to an explicit `agent` or `interface`. |
| `system_history` | Inspect messages involving the authenticated agent. An editor's project-bound Helper can inspect the whole project. Use `trace_id` to expand and `before` to paginate. |

Core prefixes the agent tools with `apteva-system_` and Helper tools with `apteva-server_`. The agent endpoint uses a dedicated loopback capability bound to the project and agent. It grants no platform management privileges. Helper cannot supply a sender or change its bound project. Native agents use explicit directed permissions by default. `policies.communication: allow` allows all pairs of distinct project agents. The legacy management MCP tool `agents_send_event` is blocked for project agents and project-bound Helper calls. Existing app channels, external protocols and operator APIs keep their separate authorization checks.

### Interactive messages in Chat and Inbox

Use `system_request` with `to: "@owner"`, the original `parent_id` and `data.card` to collect a decision. A proposal can include editable fields and named buttons. Apps can ask the same question with `AskCard`. Chat, Inbox and the bell share one request ID. Submitting a button sends a normal `reply` with the selected `choice` and validated `data.values`. Dismiss and reopen send `notice` messages to the same recipient. A dismissed proposal can be reopened in Inbox history.

The recipient acts through its existing tools and reports the result separately. For example, Helper waits for the edited answer, then calls `apteva-server_agents_create` with the confirmed name and request ID as `idempotency_key`. The gateway loads the confirmed instructions from the reply. The server verifies the project, conversation, caller and answer, consumes the review once, and applies the normal creation policy. Managed changes still require their configured verification and review. For a reviewed work item Helper calls `apteva-system_system_work_update` with `action: "create"` and the request ID as `key`.

Button labels and choices carry no tool permissions. When a tool needs approval, only a decision on its server-issued approval request allows the agent to retry that exact call once.

### Operator and app APIs

The project system API adds the following suffixes.

| Method | Suffix | Result |
| --- | --- | --- |
| GET | `/runtime` | Enabled flag, revision, agent names by key, routes, groups and interfaces |
| POST | `/interactions` | One operator input. Example body `{"action":"receive","interface":"inbox","key":"files-001","message":"List files"}` |
| GET | `/interactions?trace_id=…&before=…` | Up to 50 records newest first. Omit the trace for recent activity. Use `next` as the next cursor. |
| GET | `/conversations?agent_id=…&q=…` | Personal conversations with this agent, including empty chats and the original unnamed conversation. Optional search covers titles and messages. |
| POST | `/conversations?agent_id=…` | Use `{"action":"create","title":"Weekly memo"}`. Keep the returned `conversation` for `rename`, `archive`, `restore` or `read`. For `read`, supply the last visible message ID as `message`. |
| GET | `/interactions?agent_id=…&mine=1&conversation=…` | Personal history in one native conversation. Use `default` for the original unnamed history. Omitting the filter returns all visible conversations. |
| GET | `/news?inbox=1` | Reports, alerts, unread proactive messages, work problems and personal read positions. Combine with pending items from `/requests` by interaction ID. |
| POST | `/news` | Record a personal read receipt with `{"id":"…"}`. Add `"request":true` when opening a review or `"dismiss":true` to dismiss a notice. A request receipt cannot dismiss or decide the request. |
| GET | `/requests?answered=1` | Add `&closed=1` to include questions dismissed without an answer. Recent answered questions and their replies, subject to the same address rules as open requests. Pass `next` as `after`. |
| GET | `/work?open=1&agent=files` | Filter work by status and agent. Both filters are optional. Pass `next` as `before` for older items. |
| GET | `/work?id=…` | One item in `items`, with up to 200 recent events in chronological order. |
| POST | `/work` | Create with `{"action":"create","title":"Review","agent":"files"}`. Use the returned `id` for `assign`, `due`, `finish`, `cancel` or `reopen`. Supply `reason` for the result, cancellation or reopening. |
| GET | `/requests` | Questions and calls awaiting your answer. |
| POST | `/requests` | Send `id` and `message` for an answer. For a tool call, include `decision` set to `approve` or `reject`. |
| GET | `/approvals` | Recent tool requests visible to you, newest first. Pass `next` as `before` for older decisions. |

### Native Chat and Inbox

Use the returned conversation ID on each new `receive`. The ID stays stable when the user renames or archives the chat. Each participating agent gets its own Core thread for that conversation. The title, archive flag and read position belong to the signed-in user. Marking a chat read leaves pending questions and approvals open.

Inbox and its dashboard widget show open requests, proposals, approvals, problems, alerts and reports. The bell uses the same rows and also shows proactive messages and app notifications. An app notification for an existing request shares its row and count. Normal replies stay in Chat. Use Work for routine progress and completed results.

Open **Inbox → History** for past answers, decisions and dismissed items. Reopening a dismissed proposal brings it back for review. Reading a notice is personal. Resolving a request updates everyone who can see it.

Chat, the bell, Inbox and the dashboard widgets answer the same request ID through `POST /requests`. An ordinary message starts a new exchange. A tool decision needs an explicit approval or rejection. Repeating an identical answer returns the original receipt. A conflicting answer fails. Work keeps its own lifecycle, including when it was tracked from a message.

For local browser checks, copy `testdata/native_chat.mjs` and `testdata/chat_interruptions.mjs` to a directory with `playwright-core` installed. Set `SERVER_BIN`, `CORE_CMD` and `CHROME_BIN` to absolute paths. Each run uses a temporary account, real Core and a scripted local model.

```sh
node native_chat.mjs
TRAY=1 node native_chat.mjs
INTERRUPTIONS=reject node native_chat.mjs
INTERRUPTIONS=approve node native_chat.mjs
```

The two `INTERRUPTIONS` runs cover the final tutorial step. They send three questions in quick succession, switch conversations, leave an Inbox question pending through an unrelated message and an agent restart, then answer from the bell with Inbox and Dashboard open. They review one approval in two tabs, check the controls at 375 pixels wide and verify that a conflicting decision fails. A local weather endpoint counts calls. Rejection must produce zero calls and approval exactly one.

For the separate, billable Codex test, set `APTEVA_CORE_BIN` to the Core binary and run `APTEVA_RUN_REAL_LLM_TESTS=1 go test -count=1 -run '^TestNativeChatRealCodex$' -v .` with a local Codex login. The default is `gpt-6.2-sol`. Override it with `APTEVA_CHAT_MODEL`.

Sidecars use `AppCtx.SystemAPI().ReceiveTarget` and `Result` over the authenticated `/api/apps/callback/system` route. A running installation needs `platform.instances.write` and an enabled attachment to the destination agent. Set `agent` for a direct message or `interface` for a named route. The existing `Receive` method addresses an interface. An app can retrieve only exchanges it initiated and their direct replies.

### App adoption and upgrades

The existing `platform-info` callback advertises `system.version` 1, `direct_agents`, `threads`, `delegation`, `reply_events` and `exchange_ownership`. These describe Server support. A specific project can still deny the operation.

| SDK operation | Server checks and behavior |
| --- | --- |
| `WithDelivery(...).Receive` | An optional `thread_id` selects an existing project and installation scope. Non-main threads require `platform.threads.write`. Deleted or foreign scopes fail closed. |
| `Delegate` | The signed local MCP call authorizes one stable exchange key. The proxy strips caller-supplied proofs. The Server derives the sender and return thread, checks both attachments and enforces the project delegation policy. Optional `parent_id` inherits the parent trace only for its recipient thread. |
| `ResolveExchange` | Looks up the project, installation and stable key in the existing interaction and tracked-event ledgers. Existing tracked work retains its original owner. |
| `Result` | Returns the root and its direct reply after rechecking project, installation, attachments and thread generations. |

Pass `notify: true` at submission to request a durable reply notification. This requires `platform.events.subscribe`. The parent outcome and the existing AppBus target outbox record commit together, including when Core telemetry arrives before the receipt. The reserved subscription key `/system.interaction` is outside the app-defined namespace. The normal dispatcher delivers the sanitized `system.interaction` projection to the originating installation's `/events` handler. Retries reuse the same delivery ID. Delivery is at least once. Consumers persist a deduplication key before acknowledging. Fetch message content using `Result` with the parent ID.

Back up the database before upgrading. Keep the matching Server and dashboard together. At startup Server moves legacy work flags and decisions into `system_work_items`, `system_work_events` and `system_approvals` in a transaction. It preserves work IDs, recorded progress and consumed approvals. Chat commitments keep their work IDs and lose the synthetic input row. Reopening the database skips the conversion. The old server expects the previous schema. To roll back, restore the pre-upgrade backup along with the old binaries. Deploy the SDK before opting individual apps in. Keep saved transport ownership for every in-flight message or task. For untracked work, only the app knows whether delivery has begun. Preserve that state and finish it on the original path. Never enqueue the same input through both a thread operation and a system interaction. Use a unique key across all agents within a project and installation. The existing Core inbox still deduplicates native retries by interaction ID.

Run `GOWORK=off go test -run '^TestSystemApp' .` with `APTEVA_SYSTEM_TEST_CORE` set to the absolute path of a compatible Core checkout for the existing-thread round trip. It uses a recording provider and a temporary overlay.

### Delivery and simulation boundary

Use a unique `key` per logical operation and 1–32,768 bytes of message text. Retries reuse the key, body, sender and original thread. Different inputs under the same key conflict. A missing receipt is `unknown`. An interrupted delivery can be reclaimed after 90 seconds with the same key. Start a stopped recipient and retry with the same key. Once Core accepted an execution, a retry reads its existing receipt. A settled execution can still be `pending` until the recipient explicitly answers. Inspect the trace before starting new work.

`system_interactions` stores message content, parent links, revision, receipt and status. Treat its contents as private project data. Server sends tracked events through Core's existing `/event` inbox and acknowledges `/event-lifecycle` transitions after persistence. Install ID zero is reserved for native delivery. On the `apteva-server` AppBus lane, subscribe to `system.interaction` for messages and `system.work` for work changes. Refresh the corresponding API view for private details. Live Team consumes normal native activity events. Neither public projection includes message text. Expanded traces correlate tool names and results only through Core execution IDs and omit tool arguments and outputs.



Run `GOWORK=off go test -short -run '^TestInteraction' .`. Set `APTEVA_SYSTEM_TEST_CORE` to the absolute path of a compatible Core checkout for the additional round trip. It uses a temporary Go overlay, a recording provider, real Core tracked events and the HTTP MCP client. It leaves the Core checkout unchanged.


### Runtime compatibility and recovery

Use a matched Server and Core. Read `GET /api/projects/{id}/system/runtime` with the operator's own credentials before attaching a client. The response includes the project ID, revision, server and Core versions, supported features, current agent IDs and groups. Check `protocol` and every required feature. Older binaries that only print a version cannot advertise Core features. The SDK's `Client.Attach` checks these values. Store only the project ID, revision and required features for reconnect. Keep each person's bearer token or authenticated transport separate. Use that person's session for their decisions.

Bind models to configured providers and capabilities to authorized project connections in the document. Use `Client.Diff` for preview and `Client.ApplyReviewed` with the same document, plan and revision after review. If the connection drops during a write, reload the project and check its revision and history before deciding whether to retry. Applying a system never starts agents. Proposals still require verification against the current project and test revisions. Permission changes require an owner.

A project may set `policies.parallel` to a positive integer. Stop the project's agents before changing it. The limit covers concurrent agent turns across local Core processes. Queued tools retain the turn while executing. A pending approval holds no turn. A process exit releases its slots. Multiple independent Server hosts do not share these local locks.

A dollar budget pauses work and asks the owner when usage includes a call with no price. Token-only budgets stay independent. Pricing and spend are checked on the budget monitor's cycle. A budget cannot cancel charges already in flight.

On shutdown, Server lets Core finish or disconnect from in-flight tools. At startup Core resumes interrupted turns and reports unknown outcomes. An identical uncertain MCP operation in that session stays blocked. Reconcile the original call ID against the service before authorizing any follow-up. For irreversible operations the downstream service should also enforce idempotency.

### Customer events

A trigger may use a payload field and a separate namespace. For example, two shops can use the same customer number with different `conversation_name` values.

```yaml
capabilities:
  shop:
    events:
      message.received:
        payload:
          type: object
          required: [customer, text]
          properties:
            customer: {type: integer}
            text: {type: string}
triggers:
  incoming:
    agent: support
    capability: shop
    events: [message.received]
    conversation: customer
    conversation_name: boots-customer
```

Declare each event under its bound name. Payload schemas use the same subset as work results. Invalid data produces an owner notice without the payload and creates no work. A customer thread has separate recall and cannot use native cross-thread messages, history search or helpers. Give external services scoped credentials and enforce customer access there as well.

Adding a member to a group with a project connection named using `{{member}}` can create the connection automatically for services that explicitly require no credentials. Preauthorize separate accounts for other members. Removing a creator also removes the dependents recorded during system hiring. This ownership record is separate from proposal authorship. Older agents without explicit ownership records remain independent.

For a model with a locally negotiated price, the server operator can set `APTEVA_MODEL_PRICES` before startup. For example, `{"local-model":{"input":12,"output":24}}` sets USD per million tokens, counting cached input at the input rate. Use the model ID reported in telemetry. These overrides apply to every project on that server. Both nonnegative rates are required. Leave genuinely unknown models out of the map. A zero is an explicit declaration that those tokens are free. Use the same rates on restart.

### Running the portable conformance suite

Use a clean export of `apteva/agent-system-spec` at `ee869a04979785ace372b2d7349bf98d309155e1`. Set `SPEC` to the export directory and `BIN` to a directory containing the matched Server and Core binaries. Run from the Server repository.

```sh
bash tools/agsys/build.sh "$SPEC" "$BIN/agsys-apteva"
"$BIN/agsys-apteva" test --on apteva --command "$BIN/apteva-server"
"$BIN/agsys-apteva" test --control --on apteva --command "$BIN/apteva-server"
```

This build uses a Go overlay for the two Apteva adapter sources. The case files, assertions, control protocol and runner stay unchanged. The stock adapter discards event schemas and blocks named conversations, turn limits and cost budgets before deployment. Report results for the two adapters separately. A summary of “none failed” can include unsupported cases and behavioral differences.

For spec versions with `usd_per_million` on local models, the adapter passes those rates to the isolated test server. Conflicting rates for one model ID stop startup. The owner can extend a metered budget once per decision. A budget with missing pricing stays paused.

The adapter maps reasoning effort and imports local skill instructions from `SKILL.md` under an explicitly configured `APTEVA_SKILLS_DIR`. It does not execute skill scripts or fetch remote folders. The upstream CLI's live Apteva gate remains closed. The local HTTP control tests use scripted models and mock tools.

## Simulations

Open **Testing → Scenarios** to edit the input, participants, assertions, scripted steps, mock responses and limits. Choose **Save scenario** for an individual test. When editing several tests or changing the team, review the combined draft in **Team**. In **Testing → Runs**, choose a saved revision and a scenario to run. Unsaved definition edits are excluded. Saving a scenario creates a revision with an optimistic concurrency check. The latest 50 runs appear in history. Open a finished run to inspect its checks, individual messages, correlated tool steps and Live Team replay. Compare two runs to see the score and usage differences. A changed scenario, agent override or mode is flagged.

A minimal standalone scenario for an agent with the key `manager` follows.

```yaml
input: {agent: manager, message: Review the request}
script:
  - {agent: manager, action: reply, parent: input, message: Reviewed}
expect:
  - response_received: {from: manager, to: "@operator", contains: Reviewed}
  - edge: {count: 0}
    critical: true
limits: {duration: 1m, turns: 8}
```

| Mode | Participants | Tools and state |
| --- | --- | --- |
| `scripted` (default) | Deterministic actions routed through the interaction service | Explicit mock responses and run-local fixtures. No inference. |
| `simulated` | Temporary Core instances with the saved instructions and model bindings | Authorized fixture tools and native communication. No live app attachments. |
| `sandbox` | Temporary Core instances | Declared apps installed from available local sources into the environment. Network edge set to block and integration execution set to mock. |
| `fixture` | Existing CLI-provisioned test participants from the current revision | Owner-only inline driver with local sidecars, binary files or peer servers. The CLI controls these real resources. |

Model-backed simulations and fixture runs need explicit `allow_models`. They ignore the scripted path. Configured model providers may receive test content and charge for inference. Use synthetic data. Review scenario text, fixtures and scripts before sharing a system definition. Reports and interaction history remain in the project database after environment teardown.

The runner uses the Server environment manager and its manual clock, edge, seed and state-check services. A scripted, simulated or sandbox environment starts at 2026-01-01 UTC unless `clock` provides an RFC3339 instant. Scripted `advance` steps move this clock. Real deadlines and telemetry timestamps use wall time. A same-project sandbox snapshot may supply initial data and clock if its app sources match. Snapshots owned by another app, or containing subscriptions, managed MCPs or integration simulations, are rejected. Live connections are excluded. Use trusted sandbox apps. The environment does not isolate arbitrary native binaries at the operating-system level.

The native interaction ledger records a simulation ID. Parent IDs, sender authentication, route checks and reply rules apply within that run. Core delivery still uses the event inbox and lifecycle relay. The live communication feed excludes these entries. The existing AppBus carries `system.simulation` updates with ID, status and turn count. Retrieve the private report for messages and tool telemetry. One simulation may run per project at a time. Cancelling requests cooperative shutdown. Restart marks interrupted runs accordingly.

The integer score is the percentage of satisfied checks, rounded down. Unresolved or failed requests and missing final replies add a failing completion check. All checks must pass. Critical checks are highlighted. A `judge` rubric adds an independent Core reviewer in model modes. The reviewer sees the task and answer and receives no project tools. Optional limits include wall duration (default two minutes, maximum one hour), turns (script actions or reported model calls), tokens and cost in cents. Model budgets use observed telemetry. In-flight calls and late usage reports can exceed a limit. The runner caps participants at 64 and fails on excessive interaction or telemetry volume.

### CLI and CI

```sh
apteva test --system --project PROJECT_ID --json
apteva test --project PROJECT_ID --scenario review --repeat 3 --revision 9 --compare 8
apteva test --project PROJECT_ID --scenario-file review.yaml --agent manager
apteva test --project PROJECT_ID --scenario review --mode simulated --allow-models
```

Project tests use the configured Server and API key. The CLI pins the selected revision before repeating. The optional comparison runs the scenario at the baseline revision first. It returns a nonzero exit status for a failing candidate or execution error. `--json` includes the full report including test messages. Treat CI artifacts as private. Tier 1 and 2 stay local. Positional Tier 3 tests now use the same project simulation endpoint.

### Local app scenarios

Run `apteva test --tier 3 ./` with a matching CLI and Server. The CLI resolves the existing app YAML, provisions the test project and obtains its canonical definition and participant IDs from `GET /api/projects/{project}/system`. It submits a scoped inline driver scenario at that revision before starting the agents. No project import is required.

Server opens a managed environment for the observation clock, tracks the run through the regular simulation table and publishes `system.simulation` on AppBus. The driver clock starts at run creation and scales with the scenario speed. Timeouts use wall time. The CLI still owns local binaries, custom commands, sidecar state, event injection, thread options and remote nodes. These run with their usual access and can make real calls. Use trusted sources and an isolated project.

The same owner submits one set of named observations at `POST /api/projects/{project}/system/simulations/{id}/evidence`. Server checks the exact set, evaluates HTTP status, elapsed time, turn limits and native tool checks, and reconciles usage with its own telemetry. Checks that require local data, including JSON response contents and cross-node calls, rely on driver evidence. The report identifies those checks. A topology has one run on the primary project. Remote instances are never attached to that project's environment.

Fixture reports are for diagnostics. A driver cannot be embedded in a project definition, scheduled for evaluation, invoked by Helper or used to verify a promotion. Cancellation stops the CLI's work through the normal simulation status. The CLI handles process teardown. If the CLI is killed, Server expires the observation at its deadline.

### API and Helper

All paths below are relative to `/api/projects/{id}/system` and require project editor access or higher.

| Method and path | Purpose |
| --- | --- |
| `GET /scenarios?revision=N` | List scenarios in a revision. Zero means current. |
| `POST /scenarios` | Save `{name, document, base}` with the current revision as base. |
| `POST /simulations` | Start `{scenario, revision?, document?, agent?, mode?, allow_models?}`. A standalone document applies only to this run. |
| `GET /simulations` | Recent summaries |
| `GET /simulations/{run}` | Report with checks, trace and metrics |
| `POST /simulations/{run}/cancel` | Request cancellation |
| `GET /simulations/{run}/compare?with={baseline}` | Compare finished reports |

The Helper uses the trusted conversation project. It exposes `system_scenarios_list`, `system_scenario_create`, `system_simulate`, `system_simulations_list`, `system_simulation_get`, `system_simulation_compare` and `system_simulation_cancel`. For example, ask “Run the review scenario twice in scripted mode and explain any failed checks.” The Environments and Evals apps are optional.


## Verified versions

In **Settings → Agent system**, edit the team and select **Propose changes**. Alternatively, open **Versions** and select a previous revision to propose a rollback. Enter a reason and save the draft. Expand each field change before running verification. Compare the score, cost, duration and tokens for each pair and open either replay in Live Team. **Approve and deploy** requires confirmation by a project owner. The Versions tab also records rejected proposals and reasons.

The existing project revision history is authoritative. A draft stores the normalized candidate and the reviewed base revision, without writing live agent settings or allocating a new revision. Deployment rechecks the owner, current revision, resolved local dependencies, creation limits and stopped agents under the normal configuration locks. The decision and new project revision commit together. **Rollback** creates a fresh proposal against an earlier definition. Current scenarios and policies stay in force. As with ordinary restore, it cannot silently delete agents added since that revision. Review and remove unwanted agents separately. Deployment does not reverse external operations, messages or files.

### Policy and tests

```yaml
evolution:
  mode: approval
  allowed_changes: [instructions, model, reasoning, create_agent]
  protected: [capabilities, permissions]
  verification:
    scenarios: all
    repetitions: 2
    mode: scripted
    minimum_score: 100
    allow_regressions: false
```

Without an explicit policy, a proposal requires owner review. Ordinary agents can propose a specialist for themselves using a suitable project template or original instructions. Standalone self-edits require a deployed evolution policy. `manual` reserves proposal submission for operators. A nonempty allowed changes list must include `create_agent` and any requested instruction edits need `instructions`. Protected fields remain off limits. When a parent has an explicit `creation` override, it needs a positive `max_children` and either a matching `creation.templates` grant or explicit `creation.allow_generated` for original instructions. Zero disables specialist proposals for that parent. Removing the override restores inheritance. The Server checks the existing agent lineage, global ceilings, project `max_agents` and `max_creation_depth`, the parent’s approval mode, app attachments and permissions. A constrained specialist gets one parent delegation route and starts stopped. No live credentials are copied. Project owners use the normal definition editor to manage creation, verification and policy themselves.

For one change, use the existing `agents_create` or `agents_update` tool with the usual saved Apteva Server grant. The gateway checks the trusted project, caller and project policy. On unmanaged projects the tools retain their immediate behavior. Where a proposal is required, the receipt contains `proposal_id`, `base`, `version` and `status`. Only deployment changes the live agent. Inspect the proposal under **Testing → Changes**. Retry a create with the same `idempotency_key` to retrieve the same proposal, including after deployment. Manual evolution requires an operator. Eligible automatic scripted edits use the usual verification worker. Model calls still require explicit spending consent.

An ordinary management-enabled agent proposes a child under itself or an edit to itself. Helper may add a standalone agent or propose an edit to a project agent. A proposal can include the name, directive, mode, proactivity, model selection, reasoning and portable app or connection bindings. A specialist can only receive the parent's existing app grants. A managed create accepts a fixed project template key or original instructions. Local-only settings such as raw configuration, dynamic template links, management grants and immediate startup cannot be staged. Unsupported requests fail as a unit.

Use `system_propose` for coordinated changes such as a specialist plus updated parent instructions and a handoff test. This also remains the built-in proposal capability for participants without the management tools. The parent calls `system_relationships` and Helper calls `system_get`. Prefer a suitable allowed template. Submit one `system_propose` with `base`, `reason`, `parent`, `key`, and exactly one of `template` and `instructions`. Optional `delegation_instructions` append to the parent's role when policy permits instruction edits. In simulated or sandbox mode a `handoff_message` adds a candidate-only scenario that requires delegation, the specialist's reply and the parent's answer containing any `expected_reply`. This uses the existing team verification suite. Generated roles always need owner review. Stop the parent before deploying instruction changes.

Save a scenario before testing. The verifier takes one named scenario or all saved scenarios from the base revision. It uses independent Phase 3 environments for both sides of each pair. The configured scenario scope, fixtures, mocks, limits and scoring apply to both. The default is one scripted pair per scenario, 100 percent and no regressions. The maximum is 20 repetitions and 200 pairs per request. Every candidate trial must meet the threshold, pass all critical checks and avoid dropped passing checks or score regressions unless explicitly permitted. A runtime error, timeout or cancellation cannot qualify. Restarted jobs are marked interrupted and may be retested.

Scripts validate specified actions and permissions. Use `simulated` or `sandbox` with explicit spending consent to assess real model decisions. Each side can incur charges. Costs and limits apply per run. Automatic deployment requires an explicit allowlist, saved scenarios and verification initiated with owner authority. Rollback, app proposals, broad access changes and scripted behavioral edits still require review. Owners can still administer project configuration directly. The verification gate applies to the proposal workflow.

### Operator CLI

```sh
apteva system proposals create --base 4 --reason "Clarify routing" --document team.yaml
apteva system proposals list
apteva system proposals show ID
apteva system proposals test ID --version 1 --wait
apteva system proposals show ID
apteva system proposals apply ID --version N --yes
apteva system proposals rollback --base 5 --restore 4 --reason "Restore the previous routing"
```

Use `--project ID` for another project. `--base` is the deployed project revision. `--version` is the proposal version returned by the latest read. Verification updates it. `--wait` returns nonzero on failure. Use `--allow-models` only when explicitly authorized. See `apteva system proposals help` for single-agent edits, template-based creation, cancellation and rejection.

### Integration

Under `/api/projects/{id}/system/proposals` use GET for summaries, POST to draft, GET `/{proposal}` to inspect, and POST `/{proposal}/{test|cancel|reject|apply}` with the reviewed `version`. Tests are asynchronous. AppBus publishes `system.proposal` with identifiers and status only. The existing simulation reports have `proposal_id`, `side` and `repetition`. The existing activity stream receives the deployed agent changes.

### Test a new team before first deployment

A project owner or editor can add roles and scenarios in one draft. Choose **Propose changes**, select a verification mode, give a reason and save the proposal. Run verification and inspect the results. Only a project owner can deploy. Newly created agents stay stopped.

Helper can prepare the same proposal from an existing chat. For example, ask it to propose a support lead and two specialists, exercise ten requests and report the evidence before deployment. Helper checks app dependencies, validates the full document and calls `system_propose` with `base`, `document`, `reason` and `plan_mode`. Use `scripted` for prescribed steps. Use `simulated` with mocks or `sandbox` with isolated apps for model behavior. Model use requires explicit consent. Helper requests review after verification. The operator decides on the System page.

Team plans retain the deployed suite and verification policy. Existing cases compare the two revisions. Each added case runs only against the candidate and is marked `candidate_only`. It must pass and has no baseline score. Team plans cannot auto-deploy or grant creation authority. Save edits to existing scenarios separately.

The project-scoped Helper has `system_propose`, `system_proposals_list`, `system_proposal_get`, `system_proposal_test`, `system_proposal_cancel`, `system_proposal_request_review`, `system_proposal_reject` and `system_rollback`. Only the owner can approve deployment. Reject withdraws the owner's own Helper proposal. An ordinary agent uses its trusted identity through `apteva-system` to propose a scoped change or inspect its own receipt. A simulation participant cannot propose changes to the live system. Attached app installations can propose only scoped changes through `ctx.SystemAPI().Propose`. They receive no operator token.


## Continuous evaluation and improvement

Open **Testing → Evaluations**. An evaluation tests a saved revision in the existing isolated simulation runtime. It does not send an input to live agents. The Evaluations tab shows the current revision's latest completed run, recent history, the schedule, and pending proposals. Choose **Inspect run** or **Replay previous** to compare traces and checks. Comparison matches scenario content, mode and repetition across revisions. Changing a test starts a new baseline.

### Turn an execution into a test

1. Inspect a native trace in Communication or an agent event in Live Team history and choose **Create scenario from execution**. An operator can also submit a project-scoped agent and Core execution ID to the capture endpoint.
2. Check the original request, participants and expected reply. For metadata-only activity supply the missing request and, for scripted replay, a reply. Include an independent expectation so an incorrect recorded answer does not become the acceptance criterion.
3. Review the editable draft. Server masks common secrets and contact details on a best-effort basis. Review all free text before saving. Only correlated tool names and success flags are used to generate synthetic mocks. Check unmapped tools, failures and fixtures. Raw payloads, arguments and provider responses stay out of the draft.
4. Save under a new key. This checks the reviewed revision and creates a project version. The default script exercises the recorded route. Use simulated mode to test how a model decides. To reproduce an initial state, choose a compatible isolated snapshot from this project and run in sandbox mode. Capture never copies live app storage.

### Schedule

Add the following to the project definition after saving a scripted scenario.

```yaml
evaluation:
  schedule: daily
  scenarios: all
  repetitions: 3
  mode: scripted
  thresholds:
    minimum_score: 90
    maximum_cost_usd: 0.50
    maximum_duration: 60s
```

The default is manual, one scripted run per scenario, minimum score 100. The schedule can be hourly, daily or weekly. Server checks persisted due times every minute, runs at most one suite per project, and records interrupted runs on restart. A suite is limited to 200 trials with up to 20 repetitions per scenario. Select a single scenario key instead of `all` for targeted evaluation. Scripted checks require deterministic expectations. Simulated and sandbox runs require explicit authorization for charges. Scheduled model use needs separate owner consent bound to the current revision. Reauthorize after changes.

Reliability is the percent of trials meeting the score, cost, elapsed time and critical checks. Cost and duration thresholds are evaluated after the trial. Use scenario runtime limits for enforcement. The report links to existing simulations for telemetry, tool calls, traces and replay. AppBus publishes `system.evaluation` progress from `apteva-server` with project-scoped IDs and counts.

```sh
apteva system health --project PROJECT
apteva system capture --trace TRACE --expected "Verified" --project PROJECT > scenario.json
apteva system evaluate --project PROJECT --base 6 --wait
apteva system evaluation JOB --project PROJECT
apteva system proposals create --base 6 --evaluation JOB --reason "Repair delegation" --document candidate.yaml --project PROJECT
```

With `--wait`, a failed evaluation returns a nonzero exit code and its JSON report. Use `--allow-models` only for an authorized one-off run. Use `evaluation JOB --cancel` to cancel an active job.

### Repair and access

Use **Propose a fix** on a failed evaluation of the current revision. Edit the definition and submit a proposal. Verification reuses the saved baseline and candidate simulations, includes the failed suite and preserves the stricter score and repetition requirements. The verification and evaluation modes must agree. Linked repairs always need owner approval. Change evaluation policy separately in Evaluations.

- Operators with project editor access use GET `/api/projects/{id}/system/health`, POST `/capture`, POST `/evaluations`, GET `/evaluations/{job}` and POST `/evaluations/{job}/cancel` under the same system prefix. Only an owner can POST `/evaluation-consent` with `base` and `allow_models`. Capturing prepares a draft. Saving on a governed project requires owner access.
- Project Helper tools include `system_health`, `system_evaluate`, `system_evaluation_get`, `system_evaluation_cancel` and `system_scenario_capture`. Include `evaluation_id` in `system_propose`. Use the existing proposal tools for verification and review.
- A project owner can list agent keys in `evaluation.architects`. An architect with editor access can inspect failed checks and execution metadata, run scripted evaluations and request scripted verification and review of its own linked proposal. The existing `evolution` policy must allow the change. Simulation agents cannot call these live controls.
- Opt in attached apps by listing app capability keys in `evaluation.app_triggers`. The SDK's project-scoped `SystemAPI()` can request scripted evaluations or prepare a draft from an execution initiated by that installation. This requires an enabled binding, a running installation, `platform.instances.write` and an authorized installer. Apps receive evaluation receipts. No Evals installation is required.

