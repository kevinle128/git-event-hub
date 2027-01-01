# git-event-hub

One team-wide hub for pull request events.

The hub receives GitHub App webhooks and GitLab group webhooks. It verifies each webhook and turns it into an event of the **pr-event v1** contract. This is the internal form and the form of the `webhook` sink. The `omb` sink maps each event to OMB event contract v1, the contract that OMB owns, when it sends a batch. It sends each event to the person who opened the pull request (PR) or merge request (MR). Later events of the same PR follow the same person, because the hub remembers the PR. A CI event that names only a branch or a commit finds only an open PR, and finds none when two open PRs match, because a guess would send the event to the wrong person.

The hub stores each webhook in Postgres in one transaction. The transaction writes the receipt, the events and one outbox row for each sink. A dispatcher for each sink then delivers the events and retries them.

- The hub holds only webhook secrets and sink secrets.
- The hub never calls the GitHub API or the GitLab API.
- [OpenMausBot](https://github.com/kevinle128/OpenMausBot) (OMB) is one sink type, and it has one sink for each OMB connector. Any HTTP endpoint is another sink.

## Contents

1. [Architecture](#architecture)
2. [Event contract](#event-contract)
3. [Routing and isolation](#routing-and-isolation)
4. [Configuration](#configuration)
5. [Delivery](#delivery)
6. [HTTP API](#http-api)
7. [Add a source or a sink](#add-a-source-or-a-sink)
8. [Run locally and test](#run-locally-and-test)
9. [Deploy](#deploy)
10. [Human setup](#human-setup)

## Architecture

```text
 GitHub App webhook ──┐                                         ┌─► sink  kevin/omb-github ─► OMB /events/github-event
                      ├─► POST /hooks/{source}                  │
                                                                ├─► sink  kevin/omb-gitlab ─► OMB /events/gitlab-event
                                                                │
 GitLab group hook  ──┘        │                                ├─► sink  lan/hermes     ─► any HTTP endpoint
                               ▼                                │
                   ┌──────────────────────┐   ┌───────────┐   ┌─┴────────────────────────────┐
                   │ source: verify +     │──►│ normalize │──►│ route: owner, filters        │
                   │ delivery id          │   │ (pr-event)│   └─┬────────────────────────────┘
                   └──────────────────────┘   └─────▲─────┘     │ targets (subscriber/sink)
                                                    │           ▼
                                          PR memory │   ┌────────────────────────────────────┐
                                          (pr_index)└───│ store: ONE transaction              │
                                                        │  receipt + PR memory + events +     │
                                                        │  one outbox row per target sink     │
                                                        └──────────────┬─────────────────────┘
                                                                       ▼
                                                        dispatcher (one per sink) ─► sink.Deliver
                                                        claim → deliver → settle + delivery log
```

The hub answers the forge after the transaction commits. A crash or a down consumer loses no event.

| Package (`apps/server/internal/…`) | Role |
|---|---|
| `source`, `source/githubapp`, `source/gitlab` | Inbound port and adapters. They check the signature or token, read the delivery id and parse the payload. |
| `normalize` | Anti-corruption layer. It turns forge payloads into `prevents.Event`. It reads the PR memory to find the author of check, pipeline and comment events. |
| `route` | Decides which sinks receive an event, or why none does. |
| `store` | Postgres state through GORM: receipts, events, outbox, delivery log, PR memory. It also serves the read queries. |
| `dispatch` | One dispatcher for each sink: claim, deliver, settle, backoff, expiry. |
| `sink`, `sink/omb`, `sink/webhook`, `sink/stream` | Outbound port and adapters. `sink/stream` is the queue of one machine on the [event stream](#event-stream). |
| `hub` | The core. `Receive` handles one webhook. It also reloads the configuration and runs the dispatchers and the pruning loop. It knows no HTTP framework. |
| `httpapi` | Echo routes generated from `api/openapi.yaml`, the bearer check and the request log. |
| `config` | YAML configuration (Viper, validator) and the reloading store. |
| `app` | fx wiring: config, database, store, hub, HTTP server. The blank imports of the adapters are here. |
| `database`, `metrics`, `glob` | Postgres and migrations, Prometheus counters, glob matching. |

Other directories of `apps/server`:

- `pkg/prevents`: the public event contract (Go types and the review-block parser).
- `schema`: the JSON Schema and the TypeScript types of the contract.
- `migrations/{postgres,sqlite}`: embedded golang-migrate migrations.
- `testdata`: GitHub and GitLab webhook fixtures.
- `config/example.yaml`: the example configuration.

`apps/web` holds only the generated React shell. It has no hub screen yet.

## Event contract

Every event has the same envelope. The `data` member depends on `kind`.

| Field | Meaning |
|---|---|
| `v` | Contract version. Always `1`. |
| `id` | `<provider>:<forge delivery id>:<index>`. A repeated delivery of the same webhook gives the same id. |
| `provider` | `github` or `gitlab`. |
| `repo` | `owner/name` on GitHub. The full project path on GitLab. |
| `number` | PR number or MR iid. |
| `kind` | See the table below. |
| `headSha`, `baseRef`, `branch`, `author` | Strings, or `null` when the payload does not carry them and the PR memory does not know them. `author` is the login of the person who opened the PR or MR. |
| `occurredAt` | Time that the forge gives for the event, in UTC. |
| `data` | Kind-specific object. |

| Kind | When | Main `data` fields |
|---|---|---|
| `opened` | PR or MR opened or reopened | `title`, `url`, `draft`, `reopened` |
| `pushed` | New commits on the source branch | `before`, `after`, `url` |
| `ci.finished` | A CI run ended | `source`, `scope` (`workflow`, `suite`, `job`, `status`, `pipeline`), `name`, `status` (`passed`, `failed`, `cancelled`, `skipped`), `url`, `runId`, `failedJobs` |
| `review.finished` | A comment holds a finished review block | `source` (`ocr`), `status` (`success`, `needs-person`, `failed`), `reviewedSha`, `rounds`, `maxRounds`, `items`, `commenter`, `commentId`, `commentUrl` |
| `comment` | A comment on a pull request that is not a review summary | `commentId`, `url`, `commenter`, `edited`, `body` (cut to 32 KiB), `bodyTruncated`, `markerError` |
| `conflict` | The forge says the PR cannot be merged | `state`, `url` |
| `merged` | PR or MR merged | `mergeCommitSha`, `mergedBy`, `url` |
| `closed` | PR or MR closed without a merge | `closedBy`, `url` |

Details:

- `ci.finished.failedJobs` is never `null`. GitHub workflow and suite events list no jobs, because the webhook does not carry them. The consumer reads them from the forge.
- GitHub `check_run` events become events only when the run failed. A finished `check_suite` of GitHub Actions is dropped, because the `workflow_run` event covers it.
- The commit status context `ocr-review` is dropped. The summary comment of the review bot carries the same fact.
- The hub makes a `conflict` event in addition to `opened` or `pushed` when the forge reports a conflict.

### Review machine block

The review bot (OCR) writes this block into its summary comment:

```text
<!-- ocr-serve:v2 BASE64JSON -->
```

The hub reads only this block. It never reads the HTML around it.

- A finished chain becomes a `review.finished` event. A chain that is still `running` gives no event (drop reason `review_running`).
- `status` is `failed` when the chain failed. It is `needs-person` when a round has more real findings than fixed findings. Otherwise it is `success`. `items` lists the rounds that leave unresolved findings.
- A comment with more than one block, or a block that cannot be read, becomes a `comment` event with `markerError` set.
- The hub does not check who wrote the comment. A person can post a comment with a review block, so the consumer decides which `commenter` it trusts. `commenter` is in the data of both kinds for that reason.
- An edited GitHub comment counts as written by the account that edited it (`sender`), because an edit replaces the text. When a person edits a comment of the review bot, the event carries the login of that person in `commenter`.

### Schema and versioning

- JSON Schema: `apps/server/schema/pr-event.v1.json`.
- TypeScript types: `apps/server/schema/pr-event.v1.d.ts`.
- Go types: `apps/server/pkg/prevents`.
- A Go test checks that the schema and the types list the same kinds and providers.

Version 1 may gain optional fields. A consumer must ignore the fields that it does not know. A change that removes or renames a field needs a new version.

OMB event contract v1 belongs to OMB. The hub keeps a copy for its tests in `apps/server/internal/sink/omb/testdata/omb-contract/`.

## Routing and isolation

`route.Router` applies these rules in this order.

1. **Kind scope.** If `defaults.kinds` is not empty and the kind is not in it, the event is dropped (`kind_out_of_scope`).
2. **Owner.** The event `author` is compared with the `identities` of every enabled subscriber for the provider. The comparison ignores case. The subscriber that matches owns the event.
3. **Subscriptions (GitHub only).** A subscriber also receives a GitHub event when the repository matches a glob in one of its `subscriptions`, and the kind is in that subscription's `kinds` (or the list is empty). GitLab MRs go only to their author. This is a decision of the person.
4. **No subscriber found.** The event is dropped. The reason is `no_owner` when the event has no author. It is `no_subscriber` when the author is unknown to every subscriber.
5. **Filters.** For each selected subscriber, the subscriber `filter` must match. Then each enabled sink `filter` must match. A filter has `providers`, `repos.include`, `repos.exclude` and `kinds`. An empty field matches everything. If no sink is left, the event is dropped (`filtered`).

Every machine on the [event stream](#event-stream) is one more target of each event except `comment`, whoever opened the pull request. Subscriber and sink filters do not apply to a machine.

The result is a list of targets (`subscriber/sink`). The hub stores one outbox row for each target.

Isolation:

- A subscriber receives only the events that it owns, or that its `subscriptions` select. No other subscriber receives them.
- `GET /api/events?subscriber=<id>` returns only the sinks of that subscriber in `targets`.
- Each sink has its own queue and its own backoff. A down sink delays no other sink.
- Logs and counters carry the subscriber and sink names.

Glob rules (`repos`): `*` matches any run of characters except `/`. `**` matches any run, `/` included. Matching ignores case. `[` and `]` stand for themselves, so `*[bot]` matches a login that ends with the text `[bot]`.

### Drop reasons

The hub counts each drop in `hub_dropped_total{source,reason}`. It still answers `202`.

| Reason | Meaning |
|---|---|
| `no_owner` | The event has no author. |
| `no_subscriber` | The author is not an identity of any enabled subscriber. |
| `filtered` | A subscriber filter or every sink filter rejected the event. |
| `kind_out_of_scope` | `defaults.kinds` excludes the kind. |
| `repo_out_of_source_scope` | The event is of a repository that the `repos` globs of the source do not cover. The hub does not route it and does not remember its pull request. |
| `unsupported_event`, `unsupported_action` | The webhook type or action is not used. |
| `no_pull_request` | A check or status event names no known PR. A pull request listed with a base in another repository does not count. |
| `not_finished` | A check, workflow, pipeline or status is still running. |
| `covered_by_workflow_run` | A GitHub Actions check suite. The workflow event covers it. |
| `check_run_not_failed` | A GitHub check run that did not fail. |
| `review_status_context` | The `ocr-review` commit status. |
| `review_running` | A review block with status `running`. |
| `not_a_pull_request` | A comment on an issue, not on a PR or MR. |
| `system_note` | A GitLab system note. |
| `no_head_change` | A GitLab MR update without a new head commit. |
| `ping` | A GitHub `ping` event. |
| `no_events` | The payload gave no event and no reason. |
| `source_disabled` | The source has `enabled: false`. |

### Known limits

- **Events of a PR that the hub has never seen.** The hub learns the author of a PR from `opened`, `pushed`, `merged`, `closed` and `conflict` events. A GitHub check, workflow or status event, and every GitLab pipeline or note event, take the author from the PR memory only. If the hub never saw the PR (for example the PR was open before the hub started), these events have no author and are dropped as `no_owner`. A GitHub `issue_comment` event carries the PR author in its payload. It does not have this limit.
- A GitLab MR event names the author only by numeric id. The hub knows the author name when the person who acts is the author, or when it has seen the MR before. An MR event by another person on an MR that the hub has not seen is dropped as `no_owner`.
- GitLab MRs are never selected by `subscriptions`.
- The PR memory lives for `retention.indexDays` (60 days) after the last event of the PR.

## Configuration

The hub reads one YAML file. The default path is `/etc/git-event-hub/config.yaml`. Set another path with `-config <file>` or with the variable `HUB_CONFIG`. The example file is `apps/server/config/example.yaml`.

Rules:

- **Secrets are never in the file.** Each secret is named by the environment variable that holds it (`secretEnv`, `urlEnv`, `tokenEnv`).
- **Unknown keys are errors.** A typo stops the load.
- **Live reload.** The hub checks the file every 2 seconds (modification time and size). A valid file replaces the old configuration at once. A file that fails to load or to validate leaves the old configuration in force. The hub then logs an error and counts `hub_config_reload_failed_total`.
- **Restart needed** for `server`, `database` and `log`. Changes of environment variables also need a restart.
- **Mount the directory, not the file.** A file bind mount keeps the old inode, so the hub does not see an edit. Docker Compose mounts `apps/server/config` for this reason.
- **A sink that did not change keeps running** (and keeps its queue position) when the file reloads. A changed sink restarts.
- **Check before you deploy:** `server -check -config <file>` validates the file and reads every secret variable that the file names. It does not need the database. It prints `configuration is valid` or the first error.

A zero value takes the default. A default cannot be switched off with `0`.

### `server` (restart)

| Key | Type | Default | Meaning |
|---|---|---|---|
| `host` | string | `0.0.0.0` | Listen address. |
| `port` | int, 1–65535 | `8080` | Listen port. |
| `maxBodyBytes` | int | `26214400` (25 MiB) | Largest webhook body. A larger body gets `413`. |

### `database` (restart)

| Key | Type | Default | Meaning |
|---|---|---|---|
| `urlEnv` | string | `DATABASE_URL` | Variable that holds the Postgres URL. |
| `maxOpenConns` | int ≥ 1 | `10` | Size of the connection pool. |

### `log` (restart)

| Key | Type | Default | Meaning |
|---|---|---|---|
| `level` | `debug`, `info`, `warn`, `error` | `info` | Log level. |
| `format` | `json`, `console` | `json` | Log format. |

### `api`

| Key | Type | Default | Meaning |
|---|---|---|---|
| `tokenEnv` | string | `HUB_API_TOKEN` | Variable that holds the bearer token of `GET /api/events`, `GET /api/deliveries` and `/metrics`. If the variable is empty, these endpoints refuse every request. |
| `adminTokenEnv` | string | `HUB_ADMIN_TOKEN` | Variable that holds the admin token. It is the bearer token of the subscription endpoints (`/api/subscriptions/*`, `/api/admin/check`) and the key of the [event stream](#event-stream). If the variable is empty, the subscription endpoints answer `503` to every request and the stream closes every connection. The read token cannot call them, and the admin token cannot call the read endpoints. |

### `sources`

A list. Each entry is one forge. The hub accepts `POST /hooks/<name>`.

| Key | Type | Default | Meaning |
|---|---|---|---|
| `name` | string, required | none | URL segment. Lower case: `a-z`, `0-9`, `-`, `_`. Unique. |
| `type` | `githubapp`, `gitlab` | `githubapp` for the name `github`, otherwise the name | Adapter. |
| `enabled` | bool | `true` | A disabled source answers `202` with `ignored` and checks nothing. |
| `secretEnv` | string, required | none | Variable with the GitHub webhook secret or the GitLab secret token. For GitLab, a comma-separated list gives several tokens (one for each webhook). |
| `repos` | list of globs | all repositories | Repositories that the source may speak for. Use one source for each GitLab group webhook, with its own token and `repos`. |

An enabled source whose variable is empty stops the load.

### `defaults`

| Key | Type | Default | Meaning |
|---|---|---|---|
| `kinds` | list of event kinds | all kinds | Kinds that the hub accepts at all. |
| `delivery` | object | see below | Default retry policy of every sink. |

`delivery` (in `defaults` and in each sink; a zero field of a sink takes the default):

| Key | Type | Default | Meaning |
|---|---|---|---|
| `batchSize` | int, 0–500 | `20` | Largest number of events in one call. |
| `timeout` | duration | `10s` | Limit of one call. |
| `backoff.initial` | duration | `2s` | First wait after a failure. |
| `backoff.max` | duration | `5m` | The wait doubles up to this value. Must not be below `initial`. |
| `maxAttempts` | int | `20` | After this number of failed calls, the event becomes `failed`. |
| `maxAge` | duration | `72h` | An event that waits longer becomes `expired`. |

### `retention`

| Key | Type | Default | Meaning |
|---|---|---|---|
| `receiptsDays` | int | `14` | Webhook receipts (the deduplication window). |
| `eventsDays` | int | `30` | Events, finished outbox rows and the delivery log. |
| `indexDays` | int | `60` | PR memory, counted from the last event of the PR. |

The hub prunes once at start and then every hour. It also removes each machine of the [event stream](#event-stream) that it has not seen for 7 days, with its queue. Rows of sinks that are no longer configured go after `eventsDays` too. A sink or subscriber that is only disabled keeps its pending rows.

### `subscribers`

A list. Each entry is one team member, or one system.

| Key | Type | Default | Meaning |
|---|---|---|---|
| `id` | string, required | none | Name (same character rules as a source name). Unique. `consumer` and `machine` are reserved. |
| `enabled` | bool | `true` | A disabled subscriber receives nothing and owns no identity. |
| `identities.github` | list of strings | none | GitHub logins. Case is ignored. |
| `identities.gitlab` | list of strings | none | GitLab usernames. Include any bot or token account that agents use to open MRs. |
| `filter` | filter | none | Narrows what the subscriber receives. |
| `subscriptions` | list | none | GitHub repositories to follow whoever opens the PR. Each has `repos` (list of globs, required) and `kinds` (optional). |
| `sinks` | list, at least one | none | Delivery targets. |

One identity cannot belong to two enabled subscribers. The load fails if it does.

`filter` (subscriber and sink):

| Key | Meaning |
|---|---|
| `providers` | `github`, `gitlab`. |
| `repos.include` | Globs. Empty means all repositories. |
| `repos.exclude` | Globs. |
| `kinds` | Event kinds. |

Sink entry:

| Key | Type | Default | Meaning |
|---|---|---|---|
| `name` | string, required | none | Unique for the subscriber. The queue name is `<subscriber>/<sink>`. |
| `type` | string, required | none | Adapter: `omb` or `webhook`. |
| `enabled` | bool | `true` | |
| `filter` | filter | none | |
| `delivery` | delivery | from `defaults.delivery` | |
| any other key | | | Adapter settings. See [Delivery](#delivery). An unknown key stops the load. |

## Delivery

### Semantics

- **At least once.** The hub can send an event again (a crash after the call, a lost answer). The consumer must dedupe by event `id`.
- **Order per sink.** A dispatcher claims the oldest pending events of its sink, at most `batchSize`. It keeps the order in which the hub stored them.
- **Head-of-line backoff.** After a failure, the failed event waits `backoff.initial`. The wait doubles at each failure up to `backoff.max`. Later events of the same sink wait behind it. Other sinks are not affected.
- **`maxAttempts`.** After this number of failed calls, the event gets the state `failed`. The sink then goes on with the next event.
- **`maxAge`.** A pending event that is older than this (counted from storage) gets the state `expired`.
- **`rejected`.** The consumer refused the event for good. The hub stops sending it.
- **Outbox states:** `pending`, `done`, `rejected`, `failed`, `expired`.
- **Delivery log.** Each attempt writes one entry. Outcomes: `acked`, `retry`, `rejected`, `failed`, `expired`. Read it with `GET /api/deliveries`.
- A sink that gives no answer for any event of a batch counts every event as `retry`. When the sink answers for some events of the batch, an event without an answer was not sent: it stays pending, with no attempt counted and no log entry. A panic in a sink counts as a failed call.
- The hub saves the result of a call even when the hub stops during the call.
- A sink is "healthy" when its last call worked. A new sink is healthy until its first failure.

### `omb` sink

The sink sends OMB event contract v1. It maps each pr-event v1 event when it sends the batch. The store and the other sinks keep pr-event v1.

Settings:

| Key | Values | Meaning |
|---|---|---|
| `url` | absolute http or https URL, required | The intake of one OMB connector instance, for example `https://omb.example:8451/events/github-event`. |
| `secretEnv` | variable name, required | The HMAC key. The same value is saved in the OMB Vault for that connector. |
| `connector` | `github-event` or `gitlab-event`, required | The value of `source.connector`. It also fixes the forge: `github-event` takes only `github` events and `gitlab-event` only `gitlab` events. |

The load fails (`-check` and reload) when:

- `connector` is missing or has another value.
- The `filter.providers` of the sink entry is not exactly the forge of the connector. The error says `connector github-event needs filter.providers: [github] on this sink`. OMB refuses an event of the other forge for good, so the hub checks this at load time.
- `delivery.batchSize` is above 50. OMB takes at most 50 events per request.

If an event of the other forge reaches the sink anyway, the sink marks it `rejected` and does not send it. The same happens when an event cannot be mapped. If no event of a batch can be mapped, the sink makes no HTTP call.

Use one sink for each OMB connector. Each has its own queue, retries, health and `enabled` toggle. The last part of the URL is the OMB connector instance id. The hub does not check it.

```yaml
sinks:
  - name: omb-github
    type: omb
    connector: github-event
    url: https://omb.tailnet.example:8451/events/github-event
    secretEnv: OMB_KEVIN_GITHUB_SECRET
    filter:
      providers: [github]
  - name: omb-gitlab
    type: omb
    connector: gitlab-event
    url: https://omb.tailnet.example:8451/events/gitlab-event
    secretEnv: OMB_KEVIN_GITLAB_SECRET
    filter:
      providers: [gitlab]
```

Request:

```text
POST <url>
Content-Type: application/json
User-Agent: git-event-hub
X-Omb-Timestamp: <unix seconds>
X-Omb-Signature: sha256=<hex HMAC-SHA256 of "<timestamp>.<body>">

{"v":1,"events":[ ...OMB event contract v1... ]}
```

The key of the HMAC is the secret. The signed text is the timestamp, a dot and the raw body. The hub signs at send time, so a retry gets a new timestamp.

Mapping, for every kind:

| pr-event v1 | OMB event v1 |
|---|---|
| `id`, `repo`, `number` | `id`, `subject.repo`, `subject.number` (the id does not change) |
| `provider` | `subject.forge` |
| (sink setting `connector`) | `source.connector` |
| (constant) | `subject.kind` = `pr` |
| `kind` | `type` |
| `occurredAt` | `occurredAt` (UTC) |
| `headSha`, `baseRef`, `branch`, `author` | `data.headSha`, `data.baseRef`, `data.branch`, `data.author` (null stays null) |
| PR URL | `data.url`, and `correlation.prUrl` when it is not empty |
| `headSha` | `correlation.headSha` when it is not empty |

`correlation` is left out when it has no key.

| pr-event v1 `kind` | OMB `type` |
|---|---|
| `opened` | `pr.opened` |
| `pushed` | `pr.pushed` |
| `ci.finished` | `pr.ci.finished` |
| `review.finished` | `pr.review.finished` |
| `comment` | `pr.comment.created` |
| `conflict` | `pr.conflict.detected` |
| `merged` | `pr.merged` |
| `closed` | `pr.closed` |

| Kind | pr-event v1 `data` | OMB `data` |
|---|---|---|
| opened | `title`, `draft`, `reopened` | the same names |
| pushed | `before`, `after` | the same names |
| ci.finished | `source`, `scope`, `name`, `status`, `url`, `runId`, `failedJobs[]` | `check.source`, `check.scope`, `check.name`, `check.status`, `check.url`, `check.runId`, `check.failedJobs[]` (a missing list is `[]`) |
| review.finished | `source`, `status`, `reviewedSha`, `rounds`, `maxRounds`, `items[]`, `commenter`, `commentId`, `commentUrl` | the same names under `review` (a missing `items` is `[]`) |
| comment | `commentId`, `url`, `commenter`, `edited`, `body`, `bodyTruncated`, `markerError` | `comment.id`, `comment.url`, `comment.commenter`, `comment.edited`, `comment.body`, `comment.bodyTruncated`, `comment.markerError` |
| conflict | `state` | `conflict.state` |
| merged | `mergeCommitSha`, `mergedBy` | `merge.commitSha`, `merge.mergedBy` |
| closed | `closedBy` | `closedBy` |

**`data.url` is the PR URL.** In OMB, `data.url` is the address of the pull request, and OMB writes it over its PR record. In pr-event v1, the `url` of `opened`, `pushed`, `conflict`, `merged` and `closed` is the PR URL, so it goes to `data.url`. The `url` of `ci.finished` is the check URL and the `url` of `comment` is the comment URL, and `review.finished` has no `url`. For these three kinds `data.url` is `null`, and the URL of the kind goes to `check.url`, `review.commentUrl` or `comment.url`. OMB keeps the PR URL from an earlier event.

Answer: status `200` with

```json
{"acked": ["<event id>"], "rejected": ["<event id>"]}
```

A `rejected` item may also be `{"id": "<event id>", "reason": "<text>"}`. The reason goes to the delivery log as `rejected by omb: <reason>`. An id in neither list is sent again later. Any other status, or an answer that is not this JSON, sends the whole batch again. Status `401` means a wrong signature, `404` a connector that is off, `413` a body that is too large and `503` a missing secret in the OMB Vault.

The sink maps at send time, so events that were queued before an upgrade go out in the new form.

Contract copy: `apps/server/internal/sink/omb/testdata/omb-contract/` holds OMB's schema and conformance fixtures, taken from `server/pr-orchestrator/contract` of the OMB repository. `SOURCE.txt` names the OMB commit and the SHA-256 of each file.

```sh
OMB=<OMB checkout>/server/pr-orchestrator/contract
DST=apps/server/internal/sink/omb/testdata/omb-contract
mkdir -p $DST/fixtures/valid $DST/fixtures/invalid
cp $OMB/omb-event.v1.json $DST/
cp $OMB/conformance/fixtures/valid/*.json $DST/fixtures/valid/
cp $OMB/conformance/fixtures/invalid/*.json $DST/fixtures/invalid/
(cd $DST && find . -name '*.json' | sort | xargs shasum -a 256)   # update SOURCE.txt
```

`TestVendoredContractIsUnchanged` always runs and stops a hand edit of the copy. `TestVendoredContractMatchesOMBCheckout` compares the copy with OMB and runs only when `OMB_CONTRACT_DIR` is set to OMB's `server/pr-orchestrator/contract` folder. CI cannot see the OMB repository and skips it, so run it by hand before each change of the `omb` sink:

```sh
OMB_CONTRACT_DIR=<OMB checkout>/server/pr-orchestrator/contract \
  go test ./internal/sink/omb -run TestVendoredContractMatchesOMBCheckout -count=1 -v
```

### `webhook` sink

Settings:

| Key | Values | Default | Meaning |
|---|---|---|---|
| `url` | absolute http or https URL | none | Endpoint. |
| `mode` | `single`, `batch` | `single` | `single` sends one request for each event, with the event as the body. `batch` sends `{"v":1,"events":[…]}`. |
| `auth.type` | `none`, `hmac`, `bearer` | `none` | |
| `auth.header` | header name | `X-Signature-256` (hmac), `Authorization` (bearer) | |
| `auth.secretEnv` | variable name | none | Required for `hmac` and `bearer`. |

With `hmac`, the header value is `sha256=` and the hex HMAC-SHA256 of the raw body. With `bearer`, it is `Bearer <secret>`. Any `2xx` answer means the event was taken. Any other answer means retry. In `single` mode, the hub stops at the first failed event, so the order stays the same.

All sink requests carry `Content-Type: application/json` and `User-Agent: git-event-hub`.

## HTTP API

The contract is `apps/server/api/openapi.yaml`.

### `POST /hooks/{source}`

The body is the forge payload as sent. The signature (GitHub `X-Hub-Signature-256`) or the token (GitLab `X-Gitlab-Token`) covers the raw bytes. The hub answers with `{"accepted":n,"dropped":n,...}`.

| Status | Meaning |
|---|---|
| `202` | The hub stored the delivery. Events that no subscriber wants are counted and dropped, and the answer is still `202`. Also `202` with `ignored` for a disabled source. |
| `200` | The hub saw this delivery before (`duplicate: true`). |
| `400` | The payload does not match the forge format, or the delivery has no id. |
| `401` | The signature or token is missing or wrong. The answer never says which. |
| `404` | Unknown source name. The hub checks the name before it reads the body. |
| `413` | The body is larger than `server.maxBodyBytes`. |
| `500` | Storage error. The forge retries, and the retry is deduplicated. |

The delivery id is `X-GitHub-Delivery` for GitHub. For GitLab it is `Idempotency-Key`, then `X-Gitlab-Event-UUID`, then a hash of the body.

### `GET /healthz`

Public. It carries no repository data. It answers `200` with `status`, `version`, `contract`, `uptimeSeconds` and `sinks` (`total`, `healthy`, `pending`). It answers `503` with `status: "database unavailable"` when the database does not answer. A failing sink does not make the hub unhealthy, because a restart does not help it.

### Protected endpoints

The subscription endpoints use the admin token and are described in the next section. `GET /metrics`, `GET /api/events` and `GET /api/deliveries` need the header `Authorization: Bearer <value of the variable api.tokenEnv>`. They answer `401` when the header is wrong. They answer `401` to every request when the variable is empty.

`GET /metrics` returns counters and gauges in the Prometheus text format. Counters start from zero at each start. Main series: `hub_received_total`, `hub_refused_total`, `hub_deduped_total`, `hub_dropped_total`, `hub_queued_total`, `hub_delivered_total`, `hub_retried_total`, `hub_rejected_total`, `hub_failed_total`, `hub_expired_total`, `hub_config_reloaded_total`, `hub_config_reload_failed_total`, and for each sink `hub_queue_pending`, `hub_queue_oldest_seconds`, `hub_sink_healthy`.

`GET /api/events` returns stored events, newest first, with the state of each sink.

| Parameter | Meaning |
|---|---|
| `subscriber` | Only events for this subscriber. `targets` then lists only its sinks. |
| `provider` | `github` or `gitlab`. |
| `repo`, `number`, `kind` | Exact match. An invalid `kind` gives `400`. |
| `before` | Return events with a smaller `seq`. |
| `limit` | 1–200. Default 50. |

`GET /api/deliveries` returns the delivery log, newest first. Parameters: `subscriber`, `sink`, `eventId`, `outcome` (`acked`, `retry`, `rejected`, `failed`, `expired`), `before` (smaller `id`), `limit`.

Paging: a page that is full carries `nextBefore`. Send it as `before` to read the next page. The last page has no `nextBefore`.

```sh
curl -H "Authorization: Bearer $HUB_API_TOKEN" \
  "http://localhost:8080/api/events?subscriber=kevin&limit=20"
```

### Consumer subscriptions

A system such as a project tracker can subscribe over HTTP, without a config change or a restart. A consumer receives **every** event of the providers and kinds it chose, whoever opened the pull request, also GitLab merge requests and events with no known author. The person routing stays as it is, and a consumer is added on top of it. The global `defaults.kinds` scope still applies. The hub relays every comment and review block to a consumer that chose the kind, whoever wrote it. The consumer ignores the commenters it does not need.

All four endpoints need `Authorization: Bearer <value of the variable api.adminTokenEnv>`. A wrong or missing token gives `401`, the read token gives `403`, and an empty admin variable gives `503` to every request.

| Endpoint | Meaning |
|---|---|
| `PUT /api/subscriptions/{consumer}` | Create or replace the subscription. Body: `url` (absolute http or https URL), `secret`, `kinds` and `providers`. Saving twice is safe. Answers `200` with the subscription and its `id`. |
| `GET /api/subscriptions/{consumer}` | The current settings. The secret is never returned. `404` when there is none. |
| `DELETE /api/subscriptions/{consumer}` | Remove the subscription and drop its pending deliveries. `204`, also when it does not exist. |
| `GET /api/admin/check` | `200` when the admin token is valid. A client calls it to check an admin key before it saves it. |

`{consumer}` is the caller's stable name, 1 to 128 characters of `a-z`, `A-Z`, `0-9`, `.`, `_`, `:` and `-`, for example `plane:vtc.example.ts.net:studio`. A body with an empty `kinds` or `providers` list, an unknown kind or provider, or a bad URL gives `400`: an empty list would read as "all" elsewhere, so a subscription must name what it wants.

Delivery uses the `webhook` sink in single mode: one `POST` for each event, the pr-event v1 JSON as the body, and the header `X-Signature-256: sha256=<hex HMAC-SHA256 of the raw body with the subscription secret>`. Delivery is at-least-once, with the retry, maximum age and queue limits of `defaults.delivery`. The queue of a consumer is named `consumer/<consumer>` in the metrics and in `GET /api/events` targets; the subscriber id `consumer` is reserved. The receiver dedupes by event `id`.

The hub stores the secret in its database, because it must sign each delivery. Keep the database inside the cluster. A change takes effect at once: the router and the dispatchers are rebuilt without a restart, and the subscriptions load from the database at start.

```sh
curl -X PUT -H "Authorization: Bearer $HUB_ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d '{"url":"http://plane.example/hook","secret":"...","kinds":["opened","merged"],"providers":["gitlab"]}' \
  "http://localhost:8080/api/subscriptions/plane:demo"
```

### Event stream

A machine, for example a developer laptop, opens a WebSocket and receives the events of every project. The hub never calls the machine.

`GET /api/stream` upgrades to WebSocket. Each frame is one JSON object in a text message.

| Direction | Frame | When |
|---|---|---|
| machine to hub | `{"type":"hello","v":1,"key":"<admin token>","machineId":"<uuid>","name":"<host name>"}` | The first frame, within 10 s. |
| hub to machine | `{"type":"ready","projects":[{"provider":"github","repos":["kevinle128/*"]}]}` | After a good hello. It is always the first frame of the hub. |
| hub to machine | `{"type":"event","event":{...pr-event v1...}}` | One event. |
| machine to hub | `{"type":"ack","id":"<event id>"}` | The machine has the event. |
| hub to machine | `{"type":"projects","projects":[...]}` | After each configuration reload. |

After the hello, the hub ignores every other frame. A frame of the machine must not be larger than 32 KiB.

**Key.** The key is the admin token (`api.adminTokenEnv`). It is in the first frame, not in the URL or a header, so it does not get into access logs. Each machine with this key can also call the subscription endpoints. To revoke it, change the secret and restart the hub. Every machine and every consumer client then needs the new key.

**Projects.** `projects` has one entry for each source that is on, in the order of the configuration. `repos` are the globs of `sources[].repos`, with the [glob rules](#routing-and-isolation) of the hub. A source without `repos` accepts every repository, and its entry lists `["**"]`.

**Queue.**

- `machineId` names the queue. The client makes it once and keeps it. Two machines with one key both receive every event.
- The queue starts at the first connection. Events that came earlier are not kept.
- The queue takes every event except `comment`. `defaults.kinds` still applies.
- `data.commenter` of `review.finished` is passed on as it is. The hub does not judge it, so the client must.
- An event waits at most 7 days. Then it becomes `expired`. Being offline uses no delivery attempt, and `maxAttempts` and `backoff` do not apply to a machine.
- A machine that the hub has not seen for 7 days is removed with its queue. Its next connection starts a new queue.
- The queue is named `machine/<machineId>` in `/metrics` and in the `targets` of `GET /api/events`, and `/healthz` counts it as a sink.

**Delivery and ack.**

- The hub sends the oldest events first, at most `defaults.delivery.batchSize` at a time. It sends the next ones after every event of this group has an ack.
- An ack must come within `defaults.delivery.timeout`. If it does not, the hub closes the socket, writes a warning with the machine id and the first event without an ack, and sends the events without an ack again after the reconnect. No attempt is counted. Acks that came in time stay.
- **The client acks every `event` frame after it has stored it, and also a duplicate, a frame that it drops, and one that it cannot use.** An event that never gets an ack closes the socket at each timeout until it expires. When a full group never gets an ack, no later event arrives.
- Delivery is at least once. The client drops a repeated event `id`.
- A disconnect or a hub stop before the ack sends the event again, and so does a reload that changes `defaults.delivery`. No attempt is counted.

**Ping and close codes.** The hub pings every 30 s and closes the socket after two missed pongs. A WebSocket client answers pings by itself.

| Code | Cause | The client |
|---|---|---|
| `4401` | The key is wrong, or the hub has no admin token. | Stops. It needs another key. |
| `4409` | A newer connection with the same `machineId` replaced this one. | Does not reconnect at once. Otherwise two processes with one id close each other in a loop. |
| `1008` | No hello within 10 s, or no ack within the timeout. | Reconnects. |
| `1002` | The first frame is not a good hello: not JSON, another `type` or `v`, or a `machineId` that is not a UUID. | Needs a fix. |
| `1001` | The hub stops, or two pongs are missing. | Reconnects. |
| `1011` | The hub cannot save the machine. | Reconnects after a wait. |
| `1009` | A frame is larger than 32 KiB. | Needs a fix. |

A machine that was asleep usually receives no close frame and sees `1006`. It reconnects.

### Web UI

The web UI comes later. Its login will be VTC SSO, with the same protocol as `plans/261120-0010-vtc-sso-login` in operator-master. Until then, use the API.

## Add a source or a sink

A source and a sink are adapters. Each one lives in its own package and registers itself in `init`.

### New source (a new forge)

1. Create `internal/source/<name>/<name>.go`.
2. Implement `source.WebhookSource` (`internal/source/source.go`): `ID`, `Provider`, `Verify`, `DeliveryID`, `Parse`.
   - `Verify` checks the signature on the raw body. It must not read the body as JSON.
   - `DeliveryID` returns an id that stays the same for a retry.
   - `Parse` returns events. Call `c.Drop(reason)` when a payload gives no event. Wrap `normalize.ErrPayload` for a payload with the wrong shape.
3. Add a normalizer in `internal/normalize` if the forge needs one. Only `prevents.Event` may leave this layer.
4. Call `source.Register("<type>", New)` from `init`.
5. Add one blank import to `internal/app/app.go`:
   `_ "git-event-hub/internal/source/<name>"`.
6. Add tests with webhook fixtures in `apps/server/testdata/<forge>/`. Use `testutil.Fixture`.
7. If the forge needs a new provider value, update `pkg/prevents`, the JSON Schema and the `.d.ts` file together.

### New sink

1. Create `internal/sink/<name>/<name>.go`.
2. Implement `sink.EventSink` (`internal/sink/sink.go`): `Deliver(ctx, batch)` and `Health(ctx)`. Embed `sink.Tracker` for `Health`.
   - `Deliver` returns one `sink.Outcome` (`Acked`, `Retry` or `Rejected`) for each event. A non-nil error means the whole batch failed.
   - `Deliver` must be safe to call again with events that the consumer already has.
3. Read the settings in the factory with `sink.DecodeSettings`. `sink.Spec` also gives `Providers` (the `filter.providers` of the sink entry) and `BatchSize` (its effective `delivery.batchSize`), for an adapter that must check them. It rejects unknown keys. Read secrets only through `spec.Env`. Return an error when a secret variable is empty.
4. Call `sink.Register("<type>", New)` from `init`.
5. Add one blank import to `internal/app/app.go`.
6. Add tests. `internal/sink/sinktest` has helpers.

## Run locally and test

Requirements: Go 1.26 (the version in `apps/server/go.mod`). A C compiler for the SQLite tests (cgo). Docker for the Compose run.

### With Docker Compose

```sh
cp .env.example .env
cp apps/server/.env.example apps/server/.env   # then fill in the values
docker compose up --build
```

- `apps/server/.env` must hold a value for every secret variable that the config names. With the default `example.yaml`, these are `GITHUB_WEBHOOK_SECRET`, `GITLAB_WEBHOOK_TOKEN`, `OMB_KEVIN_GITHUB_SECRET`, `OMB_KEVIN_GITLAB_SECRET`, `HERMES_LAN_SECRET` and `HUB_API_TOKEN`. The hub does not start when a variable that the config needs is empty. Any value works for a local run.
- Compose starts the hub and Postgres 16. It sets `DATABASE_URL` for the bundled database.
- It mounts the directory `apps/server/config` read-only. `HUB_CONFIG_FILE` (default `example.yaml`) in `.env` picks the file. An edit of the file reaches the container and the hub reloads it.
- The hub listens on `127.0.0.1:${HUB_PORT:-8080}`.
- Check it: `curl http://127.0.0.1:8080/healthz`.

### Without Docker

You need a Postgres database and the same secret variables.

```sh
cd apps/server
export DATABASE_URL='postgres://USER:PASSWORD@localhost:5432/git-event-hub?sslmode=disable'
export GITHUB_WEBHOOK_SECRET=... GITLAB_WEBHOOK_TOKEN=... HUB_API_TOKEN=...
export OMB_KEVIN_GITHUB_SECRET=... OMB_KEVIN_GITLAB_SECRET=... HERMES_LAN_SECRET=...
go run ./cmd/server -config config/example.yaml
```

The hub applies the migrations at start.

Check the configuration without a database:

```sh
go run ./cmd/server -check -config config/example.yaml
```

Other flags: `-version`, and `-healthcheck <url>` (exit code 0 when the URL answers 200; the Docker health check uses it).

### Tests and checks

Run these in `apps/server`.

| Command | What it does |
|---|---|
| `go test -race ./...` | All tests on SQLite. |
| `TEST_DATABASE_URL=postgres://USER:PASSWORD@HOST:PORT/DB?sslmode=disable go test -race -count=1 ./...` | The same tests on Postgres. Each test gets its own schema. |
| `go vet ./...` | Vet. |
| `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint run ./...` | Lint. |
| `go generate ./internal/api` | Regenerate `internal/api/openapi.gen.go` after you edit `api/openapi.yaml`. |

CI (`.github/workflows/ci.yml`) runs: the generated code is up to date, vet, lint, tests on SQLite and on Postgres, `-check` on the example configuration, `-check` on `deploy/k8s/config/config.yaml`, the render check of `deploy/k8s` (`deploy/k8s/check.sh`), and the Docker build. The web job runs `bun run check-types` and `bun run build`.

The script `bun run dev:server` runs `go run cmd/server/main.go` without `-config`. Set `HUB_CONFIG` first, or use the commands above.

## Deploy

A merge to `master` builds the hub image and commits its tag to `deploy/k8s/kustomization.yaml`. Argo CD syncs the K3s cluster `common-dev` on the VTC dev server (`103.82.28.49`) from that file. The workflow is `.github/workflows/deploy.yml`. The operator steps, the Secret names, the cutover and the rollback are in `docs/deploy.md` and `deploy/k8s/README.md`.

The cluster rules are in operator-master at `docs/k3s-services.md` and the skill `.claude/skills/deploy-git-event-hub/SKILL.md`.

- The workflow builds `apps/server/Dockerfile` and pushes `ghcr.io/kevinle128/git-event-hub:<short-sha>`. It does not push a `latest` tag. Each tag stays in GHCR.
- The deploy job then sets `newTag` in `deploy/k8s/kustomization.yaml` and pushes that commit (`[skip ci]`) to `master`. Argo CD applies it.
- A deploy starts only after CI on `master` succeeds. The deploy workflow checks `deploy/k8s/config/config.yaml` again before it pushes the image. A pull request does not deploy.
- Do not `kubectl edit` live objects. Self-heal reverts them. Change Git.
- **Run one instance only.** The dispatchers do not support several replicas. Two instances would send events twice and break the order.
- **Back up Postgres before a schema change** (a new migration). A code-only deploy needs no backup. The backup command is in `docs/deploy.md`.
- Migrations run at start. Keep `migrations/postgres` and `migrations/sqlite` in step.
- Put secrets in the Kubernetes Secret `git-event-hub-env`, created by hand from the OMB Vault. Never put a secret in the config file or in Git. The key names are in `deploy/k8s/README.md`.
- Edit `deploy/k8s/config/config.yaml` to change subscribers or sinks. The ConfigMap is mounted as a directory, so the hub sees the updated file within seconds after Argo CD syncs it. A restart is needed only for `server`, `database`, `log` and environment variables.
- The image has no cgo and no SQLite. It runs as the user `hub`. The health check calls `/healthz`.
- The hub publishes host port 8099 on the tailnet address of the node (`100.88.18.71`). Tailscale Funnel on port 8443 is the public front. In the cluster, other services call `http://hub.git-event-hub.svc.cluster.local:8080`. See `docs/deploy.md`.

## Human setup

Do these steps once, in this order. Replace `<funnel host>` with the public host name of the VTC dev server. It is `vtc.taildae6a9.ts.net`, the host that OCR uses (see `docs/ocr-review.md` in operator-master).

Funnel serves each service on its own path of port 8443 (OCR uses `/ocr`, and n8n uses `/webhook`). Funnel removes the path prefix before it forwards the request. Add a Funnel path for the hub that forwards to the hub port. Then use that path as `<hub path>` below. If you give the hub the whole port, leave `<hub path>` out.

### 1. GitHub App

Create the App in the GitHub settings of the account or the organization.

| Setting | Value |
|---|---|
| Name | For example `vtc-git-event-hub`. |
| Homepage URL | The repository URL, `https://github.com/kevinle128/git-event-hub`. |
| Webhook: Active | On. |
| Webhook URL | `https://<funnel host>:8443/<hub path>/hooks/github` |
| Webhook secret | A long random value. Put the same value in the variable `GITHUB_WEBHOOK_SECRET` of the hub. |
| SSL verification | Enabled. |

Repository permissions. The hub itself needs only the webhooks. OMB later uses the private key of the same App, so set all of these now:

- Contents: Read and write
- Pull requests: Read and write
- Checks: Read-only
- Commit statuses: Read-only
- Actions: Read-only
- Issues: Read-only
- Metadata: Read-only

Subscribe to these events: **Pull request**, **Check run**, **Check suite**, **Workflow run**, **Status**, **Issue comment**.

Then:

1. Install the App on each team account or organization, with access to all repositories.
2. Add the GitHub login of each member to `identities.github` of that member in the config file.
3. Keep the private key of the App for OMB. The hub never needs it.

### 2. GitLab group webhook

In the GitLab group: **Settings → Webhooks → Add new webhook**.

| Setting | Value |
|---|---|
| URL | `https://<funnel host>:8443/<hub path>/hooks/gitlab` |
| Secret token | A long random value. Put it in the variable `GITLAB_WEBHOOK_TOKEN` of the hub. For several webhooks, use one token each and separate them with commas in the variable. |
| Triggers | **Merge request events**, **Pipeline events**, **Comments** |
| Enable SSL verification | On |

Group webhooks need GitLab Premium. Without Premium, add the same webhook to each project.

Then add the GitLab username of each member to `identities.gitlab`. Add every bot or token account that agents use to open MRs. An MR that is opened by an account that is not listed is dropped as `no_subscriber`.

### 3. Secrets

Set these variables in the environment of the hub. Do not write them in the config file or in Git. On K3s, each name is a key of the Secret `git-event-hub-env`. The key names are in `deploy/k8s/README.md`. A person creates the Secret. The deploy job does not write it.

| Variable | Used for |
|---|---|
| `DATABASE_URL` | Postgres URL (`database.urlEnv`). |
| `GITHUB_WEBHOOK_SECRET` | GitHub App webhook secret. |
| `GITLAB_WEBHOOK_TOKEN` | GitLab secret token (several tokens: comma-separated). |
| `HUB_API_TOKEN` | Bearer token of `GET /api/events`, `GET /api/deliveries` and `/metrics`. If it is empty, these endpoints refuse every request. |
| `HUB_ADMIN_TOKEN` | Bearer token of the subscription endpoints (`/api/subscriptions/*`, `/api/admin/check`). If it is empty, these endpoints answer `503`. |
| One variable for each sink | The `secretEnv` of the sink, for example `OMB_KEVIN_GITHUB_SECRET`. The same value must be configured in the consumer so that it can verify the signature. For OMB, save it in the OMB Vault under the secret name of the connector (`GITHUB_EVENT_HUB_SECRET` or `GITLAB_EVENT_HUB_SECRET` by default). |

### 4. Check

1. `server -check -config <file>` with the real environment.
2. Send a test delivery from the GitHub App page (**Advanced → Recent deliveries → Redeliver**) or from the GitLab webhook page (**Test**). A `202` answer means the hub stored it.
3. Read the result: `GET /api/events` and `GET /api/deliveries` with the bearer token.
