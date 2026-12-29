# Deployment configuration

Flow uses environment variables for infrastructure and authentication choices,
and an optional YAML [configuration file](#configuration-file) for the same
non-secret settings plus defaults for new workspaces, teams and members.
Configuration is validated before migrations or the HTTP listener start. A
selected backend with missing required values causes a clear startup error.
Secrets may be supplied as `VARIABLE_FILE=/run/secrets/name`; the file value
takes precedence over `VARIABLE`.

For application bot setup, permissions, account linking, and group bindings,
see [Feishu and Lark integrations](feishu-lark.md).

## Configuration file

Besides environment variables, Flow reads an optional YAML file, typically
mounted from a Kubernetes ConfigMap. It carries two kinds of settings:

- `server:` the non-secret server settings that environment variables set
  today (application URL, logging, database pool, Redis, storage, sign-in
  methods, Flow Agent model, SMTP, ...), with the variable each key sets;
- `defaults:` application defaults for objects Flow creates: new workspaces,
  new teams and members' personal settings (language, estimates, cycles,
  triage, feature switches, theme, notifications, ...). These have no
  environment variable.

Point Flow at the file with `FLOW_CONFIG_FILE=/etc/flow/config.yaml` or the
`--config /etc/flow/config.yaml` flag (the flag wins). Without either, nothing
changes: Flow runs exactly as before.

### Precedence

**Built-in default < config file < environment variable.** A `server:` key
sets its variable only when the environment does not set it (an empty value
counts as unset). [File-only settings](#file-only-settings) have no
environment override. At startup Flow logs how
many settings came from the file and which variables the environment
overrode.

The container image presets `FLOW_DATABASE_DRIVER`, `FLOW_DATABASE_PATH`,
`FLOW_STORAGE_DRIVER`, `FLOW_STORAGE_LOCAL_PATH`, `FLOW_STATIC_PATH`,
`FLOW_ASSET_PREVIOUS_PATH` and `FLOW_APP_URL` with `ENV`. Those are
environment variables too, so outside Helm they win over the file's
`server:` keys of the same name: keep setting them the way you do today and
use the file for everything else. The Helm chart instead writes a
`config.file` value into its own variable, so there the file wins over the
chart's values; see [Helm](#helm).

### Defaults apply to new objects only

`defaults:` never rewrites settings people already have:

| Section | Applied when |
| --- | --- |
| `defaults.workspace` | A workspace is created (from the app or `POST /api/workspaces`), including its workflow statuses and labels, which its teams share (see [Workflow statuses and labels](#workflow-statuses-and-labels)). |
| `defaults.team` | A team is created, including a new workspace's first team. A team created with "copy settings from" or as a sub-team takes the other team's settings instead. With `cycles.enabled` and `autoCreate`, Flow schedules upcoming cycles. The first starts on the next configured start day in the team's timezone. |
| `defaults.user` | A member's personal settings (and notification preferences) in a workspace are first created: when they create or join the workspace. Members who already have settings keep them. |

Changing a default later affects only what is created afterwards. Existing
workspaces, teams and members are changed in their settings pages, as before.

### Language

Flow keeps the interface language per member (Settings > Preferences >
Language); there is no workspace-wide language. `defaults.user.language`
(`en-US` or `zh-CN`, the languages of the web app) therefore does two
things:

- it is the language of new members' personal settings, so everyone who joins
  sees Flow in that language until they choose another;
- the sign-in pages use it for a browser that has not chosen a language
  (`GET /api/auth/providers` returns it as `defaultLanguage`); without it they
  follow the browser's language, as before. A language chosen on the device
  always wins, and after sign-in the member's own language applies.

Without a configuration file, set `FLOW_DEFAULT_LANGUAGE=zh-CN` (or `en-US`)
for the same effect. It accepts exactly the languages the file accepts (an
unsupported value stops startup) and, like every variable, wins over
`defaults.user.language` when both are set. An empty value is unset.

The "Getting started" issues of a new workspace are written in its creator's
language.

### Workflow statuses and labels

Issue statuses and labels belong to a workspace: a new workspace gets one set
and all its teams share it until a team customizes its own statuses in team
settings. The file can replace Flow's built-in set for new workspaces:

```yaml
defaults:
  workspace:
    workflowStates:
      - {name: Backlog, type: backlog, color: "#BEC2C8"}
      - {name: Todo, type: unstarted, color: "#E2E2E2", default: true}
      - {name: In Progress, type: started, color: "lch(80% 90 85)"}
      - {name: In Review, type: started, color: "#4EA7FC"}
      - {name: Done, type: completed, color: "lch(48% 59.31 288.43)"}
      - {name: Canceled, type: canceled, color: "#95A2B3"}
      - {name: Duplicate, type: duplicate, color: "#95A2B3"}
    labels:
      - {name: Bug, color: "#EB5757"}
      - {name: Roadmap, color: "#18B99A", resourceType: project}
    labelGroups:
      - name: Area
        color: "#4EA7FC"
        labels:
          - {name: Backend}
          - {name: Frontend, color: "#BB87FC"}
```

- `workflowStates` lists the statuses in board order. Each has a `name`
  (unique, ignoring case), a `type` (`backlog`, `unstarted`, `started`,
  `completed`, `canceled`, or `duplicate`), and optionally a `color` (`#RRGGBB`
  or `lch(L% C H)`, default `#6B6F76`), a `description` and a `position`
  (a number; the list order by default; positions must be unique). Every type
  from `backlog` to `canceled` needs at least one status, because teams and
  automations rely on them (Flow also refuses to delete the last status of a
  type). At most one status has `default: true`: new issues start there; without
  it the first `backlog` status is the default. The status of type `duplicate`
  is the reserved canceled status issues marked as duplicates move to (it
  cannot be renamed, retyped or deleted); without one Flow adds its own
  "Duplicate" status after the others.
- `labels` are labels outside a group: `name`, optional `color` (`#RRGGBB`,
  default `#5E6AD2`), `description` and `resourceType` (`issue`, the default,
  `project` or `initiative`).
- `labelGroups` are groups with their `labels` (which take the group's
  `resourceType`); a group has a `name`, optional `color` (default `#8B8D98`),
  `description` and `resourceType`.
- Label names are unique (ignoring case) among the labels of one resource
  type, in or outside groups; group names are unique per resource type.
- Setting `labels` or `labelGroups` replaces Flow's built-in labels (Bug,
  Feature, Improvement) with exactly the listed ones; `labels: []` starts new
  workspaces without labels. Leave both out to keep the built-in labels, and
  leave out `workflowStates` to keep the built-in statuses.

As with every default, only workspaces created afterwards get them. Existing
workspaces keep their statuses and labels, and a team created in an existing
workspace shares that workspace's statuses, as before. "Copy settings from"
and sub-teams still copy or inherit the other team's statuses.

### Validation

The file is checked before anything else starts, and any problem stops the
server with the file, line and key:

- unknown keys (`config file /etc/flow/config.yaml:12: defaults.team.estimate:
  unknown key (allowed here: autoArchiveMonths, autoClose, cycles, ...)`);
- wrong types: booleans are `true`/`false`, numbers are whole numbers,
  durations are Go durations such as `30s` or `2h`, lists are YAML lists;
- values outside their allowed set or range (`defaults.user.language: must be
  one of en-US, zh-CN (got "fr-FR")`, `defaults.team.cycles.durationWeeks: must
  be between 1 and 8`), time zones that are not IANA names, URLs that are not
  http(s) or carry credentials;
- a key set twice, more than one YAML document, or `version` other than `1`.

Omit a setting or use YAML null (`key:`, `key: ~` or `key: null`) to keep the
default. This also works for individual variables under `server.env`.

A quoted `""` is an empty string. You can use it under `server.env` or for
free text such as `server.staticPath`. Numbers, booleans, durations, URLs
and settings with a fixed list of choices require a valid value. For example,
leave `maxOpenConns:` and `recordJournalCapture:` blank to use their defaults.

### Secrets stay out of the file

The file usually lives in a ConfigMap, which is not meant for secrets, so
Flow refuses them: a key named like a secret anywhere in the file (`password`,
`secret`, `apiKey`, `token`, `privateKey`, `accessKeyId`, `credentials`, ...),
the credential-bearing settings `server.database.url`, `server.redis.url` and
`server.redis.username`, and secret variables under `server.env`
(`FLOW_*_KEY`, `*_SECRET`, `*_TOKEN`, `*_PASSWORD`, `FLOW_DATABASE_URL`,
`FLOW_REDIS_URL`, `FLOW_MCP_CREDENTIALS`, ...) all stop startup with an error
that names the variable to use instead, without repeating the value. Pass
secrets as environment variables from a Kubernetes Secret (or as
`VARIABLE_FILE` paths, which are allowed). The Helm chart refuses them in
`config.file` before anything is applied.

### Helm

Put the file under `config.file` in your values. The chart renders it as
`config.yaml` in the `<release>-config` ConfigMap, mounts it read-only at
`/etc/flow`, sets `FLOW_CONFIG_FILE=/etc/flow/config.yaml`, and annotates the
Pods with its checksum so they roll when it changes:

```yaml
config:
  appUrl: https://flow.example.com
  file:
    defaults:
      user:
        language: zh-CN
      team:
        estimates:
          type: fibonacci
        cycles:
          enabled: true
```

To manage the ConfigMap yourself, set `config.fileConfigMap.name` (and `key`,
default `config.yaml`) instead; Pods then do not roll on their own when it
changes. The environment-variable ConfigMap keeps working as before.

Chart values for [file-only settings](#file-only-settings), such as
`storage.uploadMaxBytes`, are written into the rendered `config.yaml` (so the
chart renders a config file for them even without `config.file`); a key
`config.file` sets itself wins. By default the rendered file enables
[Private team documents](#private-team-documents). With `config.fileConfigMap`,
set file-only overrides in the external file.

#### Precedence with Helm

The chart sets many `FLOW_*` variables from its own values (`config.appUrl`,
`config.logLevel`, `database.*`, `redis.*`, `storage.s3.*`, ...), and the
image presets a few more. So that a `server:` key in `config.file` still
takes effect, the chart writes the file's value into its own variable for
the same setting (marked `# config.file` in the rendered ConfigMap). From
highest to lowest:

1. Variables you set yourself: `config.env`, `coding.extraEnv`, `extraEnv`,
   `extraEnvFrom`, `secrets.env` and `secrets.existingSecret`. They win over
   the file, as every environment variable does.
2. `config.file`: a `server:` key, or a `server.env` entry.
3. The chart's value for the setting (`config.appUrl`, `config.logLevel`,
   `config.logFormat`, `database.maxOpenConns`, `redis.prefix`,
   `storage.s3.bucket`, `integrations.chat.platform`, the coding session
   values, ...), including its defaults.
4. Flow's built-in default.

For example, with `config.appUrl: https://chart.example.com` and
`config.file.server.appUrl: https://flow.example.com`, Flow uses
`https://flow.example.com`; add `FLOW_APP_URL` to `config.env` and that
value wins over both. Set each setting in one place to keep this simple.

A few settings follow from the Pod the chart builds, and `helm template`
fails when `config.file` sets one of them (as a key or under `server.env`)
while the chart manages it, naming the chart value to use instead:

| Key under `server:` | Variable | Use instead |
| --- | --- | --- |
| `httpAddr` | `FLOW_HTTP_ADDR` | nothing: the chart serves on port 8080 |
| `staticPath`, `assets.previousPath` | `FLOW_STATIC_PATH`, `FLOW_ASSET_PREVIOUS_PATH` | nothing: paths inside the image |
| `assets.peers`, `assets.sharedPath` | `FLOW_ASSET_PEERS`, `FLOW_ASSET_SHARED_PATH` | `assets.peerFallback`, `assets.shared` |
| `database.driver` | `FLOW_DATABASE_DRIVER` | `database.driver` |
| `redis.mode` | `FLOW_REDIS_MODE` | `redis.mode` or `redisBundled.enabled` |
| `storage.driver`, `storage.localPath` | `FLOW_STORAGE_DRIVER`, `FLOW_STORAGE_LOCAL_PATH` | `storage.driver`, `storage.persistence` |
| `outbound.trustedCaFile` | `FLOW_TRUSTED_CA_FILE` | `outbound.trustedCA` |

Server settings the chart does not set (most of them: agent, sign-in,
retention, SMTP, ...) reach Flow from the file directly. With
`config.fileConfigMap` the chart cannot read the file, so its own variables
win over the file's `server:` keys for the same settings; set those through
chart values there.

### Docker Compose

Mount the file and name it (commented example in `docker-compose.yml`). The
compose file sets most `FLOW_*` variables with defaults, and those win over the
file's `server:` keys; use the file there for `defaults:` and for server
settings the compose file does not set.

```yaml
services:
  app:
    environment:
      FLOW_CONFIG_FILE: /etc/flow/config.yaml
    volumes:
      - ./flow-config.yaml:/etc/flow/config.yaml:ro
```

### Full example

Every key is optional. This is
[`deploy/helm/flow/examples/config.yaml`](../deploy/helm/flow/examples/config.yaml):

```yaml
# Flow configuration file (docs/configuration.md, "Configuration file").
# Mount it read-only and point FLOW_CONFIG_FILE (or --config) at it, e.g.
# /etc/flow/config.yaml from a Kubernetes ConfigMap.
#
# Precedence: built-in default < this file < environment variable.
# Omit a key or use YAML null to keep the default.
# Unknown keys, wrong types and values outside the allowed set stop the
# server at startup with the file, line and key. Secrets (passwords, API
# keys, tokens, client secrets, database and Redis URLs) are refused here:
# pass them as environment variables from a Kubernetes Secret.
version: 1

# Server settings. If the comment names a FLOW_* variable, the key sets it
# unless the environment already sets it. With the Helm chart (config.file)
# a key wins over the chart's value for the same variable; the keys marked
# "not with Helm" follow from the chart's Pod and stay commented out there.
server:
  listReads: {windowSeconds: 600, signal: 1700000, refusal: 4200000, refuse: false}
  appUrl: https://flow.example.com          # FLOW_APP_URL
  # httpAddr: ":8080"                       # FLOW_HTTP_ADDR (not with Helm: port 8080)
  log:
    level: info                             # FLOW_LOG_LEVEL: debug | info | warn | error
    format: json                            # FLOW_LOG_FORMAT: text | json
  database:
    # Startup prepares the database. For an optional full scan, run
    # /app/flow-api metadata-prepare only on a copy or with all writers stopped.
    # Check MySQL triggers first. See docs/bounded-metadata-activation.md.
    # Drop FLOW_SYNC_V2, FLOW_SYNC_MANIFEST and FLOW_INDEXED_READS from server.env
    # and the deployment environment. Clients negotiate ready sync capabilities.
    # Keep FLOW_RECORD_PEER_SYNC=off during upgrades. The journal stays active.
    # Switch all replicas to "on" together only with shared coordination.
    # driver: postgres                      # FLOW_DATABASE_DRIVER: sqlite | postgres | mysql (not with Helm: database.driver)
    # For a workflow transaction limit error (413), see maxTransactionBytes in docs/configuration.md.
    # Omit maxOpenConns for 1 on SQLite and 20 on MySQL and PostgreSQL.
    maxIdleConns: 10                        # FLOW_DATABASE_MAX_IDLE_CONNS
    connMaxLifetime: 30m                    # FLOW_DATABASE_CONN_MAX_LIFETIME
    # metadataSpoolBytes: 4294967296         # disk quota in bytes (Helm: database.metadataSpoolBytes)
    # authorizationStatementTimeoutMs: 2000 # per authorization statement (Helm: database.authorizationStatementTimeoutMs)
    # url: is a secret: set FLOW_DATABASE_URL from a Secret.
  documents:
    teamRestrictions: true                  # Default. Set false to block new team restrictions.
  redis:
    # mode: standalone                      # FLOW_REDIS_MODE: disabled | standalone | cluster (not with Helm: redis.mode)
    prefix: flow                            # FLOW_REDIS_PREFIX
  storage:
    # driver: s3                            # FLOW_STORAGE_DRIVER: local | s3 (not with Helm: storage.driver)
    s3:
      bucket: flow-uploads                  # FLOW_S3_BUCKET
      region: us-east-1                     # FLOW_S3_REGION
      pathStyle: false                      # FLOW_S3_PATH_STYLE
  retention:
    trashDays: 30                           # FLOW_TRASH_RETENTION_DAYS
    domainEventDays: 90                     # FLOW_DOMAIN_EVENT_RETENTION_DAYS
    workspaceDeletionDays: 30               # FLOW_WORKSPACE_DELETION_GRACE_DAYS
    auditLogDays: 180                       # FLOW_AUDIT_LOG_RETENTION_DAYS (0 keeps every entry)
  auditLog:
    ip: truncated                           # FLOW_AUDIT_LOG_IP: truncated | full | off
  auth:
    email:
      enabled: true                         # FLOW_AUTH_EMAIL_ENABLED
    autoProvision: false                    # FLOW_AUTH_AUTO_PROVISION
    allowedDomains: [example.com]           # FLOW_AUTH_ALLOWED_DOMAINS
    oidc:
      enabled: false                        # FLOW_AUTH_OIDC_ENABLED
      issuerUrl: https://login.example.com  # FLOW_OIDC_ISSUER_URL
      clientId: flow                        # FLOW_OIDC_CLIENT_ID (the secret stays in FLOW_OIDC_CLIENT_SECRET)
      scopes: [openid, profile, email]      # FLOW_OIDC_SCOPES
      roleClaim: groups                     # FLOW_OIDC_ROLE_CLAIM
      roleMapping:                          # FLOW_OIDC_ROLE_MAPPING
        flow-admins: admin
      defaultRole: member                   # FLOW_OIDC_DEFAULT_ROLE
  agent:
    enabled: true                           # FLOW_AGENT_ENABLED (the key stays in FLOW_AGENT_API_KEY)
    protocol: openai-responses              # FLOW_AGENT_PROTOCOL
    baseUrl: https://api.openai.com/v1      # FLOW_AGENT_BASE_URL
    model: gpt-5-mini                       # FLOW_AGENT_MODEL
    timeout: 60s                            # FLOW_AGENT_TIMEOUT
  smtp:
    host: smtp.example.com                  # FLOW_SMTP_HOST
    port: 587                               # FLOW_SMTP_PORT
    from: flow@example.com                  # FLOW_SMTP_FROM
  workspaces:
    regionSelector: false                   # FLOW_WORKSPACE_REGION_SELECTOR_ENABLED
  # For project, initiative and resource windows, give all servers the same
  # FLOW_CONNECTOR_SECRET_KEY through the environment or a mounted secret.
  # Any other non-secret FLOW_* or OTEL_* variable by name.
  env:
    FLOW_CODING_MAX_SESSIONS: "20"

# Defaults for objects Flow creates. They apply when the object is created
# (a new workspace, a new team, a member's settings the first time they
# appear in a workspace) and never change settings people already have.
defaults:
  workspace:
    region: us                              # FLOW_WORKSPACE_DEFAULT_REGION
    tutorial: true                          # FLOW_WORKSPACE_TUTORIAL ("Getting started" issues)
    fiscalMonth: January                    # first month of the fiscal year
    guestsAllowed: true
    sessionDurationDays: 30                 # 1 to 365
    invitePermission: admins                # members | owners_and_admins | owners | admins
    teamCreatePermission: members           # members | owners_and_admins | owners | admins
    inviteLinksEnabled: false
    allowedDomains: []                      # email domains allowed to join the workspace
    features:                               # Settings > Features switches of a new workspace
      initiatives: true
      customer-requests: true
      releases: true
      pulse: true
      asks: true
      loops: true
      ai: true
      triage-intelligence: false
    workflowStates:                         # replaces the built-in statuses; teams share them
      - {name: Backlog, type: backlog, color: "#BEC2C8"}
      - {name: Todo, type: unstarted, color: "#E2E2E2", default: true}
      - {name: In Progress, type: started, color: "lch(80% 90 85)"}
      - {name: In Review, type: started, color: "#4EA7FC"}
      - {name: Done, type: completed, color: "lch(48% 59.31 288.43)"}
      - {name: Canceled, type: canceled, color: "#95A2B3"}
      - {name: Duplicate, type: duplicate, color: "#95A2B3"}
    labels:                                 # labels and labelGroups replace the built-in labels
      - {name: Bug, color: "#EB5757"}
      - {name: Feature, color: "#BB87FC"}
    labelGroups:
      - name: Area
        color: "#4EA7FC"
        labels:
          - {name: Backend}
          - {name: Frontend}
  team:
    timezone: Etc/UTC                       # IANA time zone
    defaultPriority: none                   # none | urgent | high | medium | low
    estimates:
      type: fibonacci                       # notUsed | exponential | fibonacci | flow | tShirt
      allowZero: false
      extended: false
      countUnestimated: true                # count unestimated issues as 1 point
    triage:
      enabled: false
      requirePriority: false
    autoClose:
      parentIssues: false
      subIssues: false
      staleIssues: false
      staleMonths: 6                        # 1 to 24
    autoArchiveMonths: 6                    # 1 to 24
    cycles:
      enabled: true
      durationWeeks: 2                      # 1 to 8
      cooldownWeeks: 0                      # 0 to 8
      startDay: monday                      # sunday … saturday
      upcomingCycles: 2                     # 1 to 15
      autoCreate: true
      moveUnfinished: true                  # move unfinished issues to the next cycle, except Backlog issues
  user:
    language: zh-CN                         # en-US | zh-CN; also the sign-in pages' language (FLOW_DEFAULT_LANGUAGE)
    theme: system                           # system | light | dark
    firstDayOfWeek: monday                  # locale | monday … sunday
    homeView: agent                         # agent | inbox | myIssues
    displayNames: fullName                  # fullName | firstName | username
    fontSize: default                       # small | default | large
    notifications:
      email: true
      desktop: true
      emailFormat: digest                   # digest | immediate
```

### Application defaults reference

| Key | Built-in default | Values |
| --- | --- | --- |
| `defaults.workspace.region` | `us` (`FLOW_WORKSPACE_DEFAULT_REGION`) | `us`, `eu`, `uk`, `ca`, `cn`, `asia`, `jp`, `sg`, `in`, `au`, `br`: the region label new workspaces declare; it does not move data ([Workspace region and data residency](#workspace-region-and-data-residency)) |
| `defaults.workspace.tutorial` | `true` (`FLOW_WORKSPACE_TUTORIAL`) | create the "Getting started" issues |
| `defaults.workspace.fiscalMonth` | `January` | `January` … `December` |
| `defaults.workspace.guestsAllowed` | `true` | boolean |
| `defaults.workspace.sessionDurationDays` | `30` | 1 to 365 |
| `defaults.workspace.invitePermission` | `admins` | `members`, `owners_and_admins`, `owners`, `admins` |
| `defaults.workspace.teamCreatePermission` | `members` | same as above |
| `defaults.workspace.inviteLinksEnabled` | `false` | boolean |
| `defaults.workspace.allowedDomains` | `[]` | email domains allowed to join |
| `defaults.workspace.features.<flag>` | on, except `triage-intelligence` | `ai`, `ai-agent`, `asks`, `audit-log`, `coding-sessions`, `customer-requests`, `dashboards`, `documents`, `emojis`, `initiatives`, `loops`, `pulse`, `recently-deleted`, `releases`, `triage-intelligence` |
| `defaults.workspace.workflowStates` | Backlog, Todo, In Progress, Done, Canceled (+ Duplicate) | list of `name`, `type`, `color`, `description`, `position`, `default` ([details](#workflow-statuses-and-labels)) |
| `defaults.workspace.labels` / `labelGroups` | Bug, Feature, Improvement; no groups | lists of labels and groups ([details](#workflow-statuses-and-labels)) |
| `defaults.team.timezone` | `Etc/UTC` | IANA time zone |
| `defaults.team.defaultPriority` | `none` | `none`, `urgent`, `high`, `medium`, `low` |
| `defaults.team.detailedHistory` | `false` | boolean |
| `defaults.team.estimates.type` | `notUsed` (estimates off) | `notUsed`, `exponential`, `fibonacci`, `flow`, `tShirt` |
| `defaults.team.estimates.allowZero` / `extended` | `false` | boolean |
| `defaults.team.estimates.countUnestimated` | unset (counted as 1 point) | boolean |
| `defaults.team.triage.enabled` / `requirePriority` | `false` | boolean |
| `defaults.team.autoClose.parentIssues` / `subIssues` / `staleIssues` | `false` | boolean |
| `defaults.team.autoClose.staleMonths` | `6` | 1 to 24 |
| `defaults.team.autoArchiveMonths` | `6` | 1 to 24 |
| `defaults.team.cycles.enabled` | `false` | boolean |
| `defaults.team.cycles.durationWeeks` | `2` | 1 to 8 |
| `defaults.team.cycles.cooldownWeeks` | `0` | 0 to 8 |
| `defaults.team.cycles.startDay` | `monday` | `sunday` … `saturday` |
| `defaults.team.cycles.upcomingCycles` | `2` | 1 to 15 |
| `defaults.team.cycles.autoCreate` | `true` | boolean |
| `defaults.team.cycles.autoAddStarted` / `autoAddCompleted` | `false` | boolean |
| `defaults.team.cycles.moveUnfinished` | `true` | move unfinished issues to the next cycle, except Backlog issues |
| `defaults.user.language` | `en-US` (sign-in pages: the browser's); `FLOW_DEFAULT_LANGUAGE` wins | `en-US`, `zh-CN` |
| `defaults.user.theme` | `system` | `system`, `light`, `dark` |
| `defaults.user.firstDayOfWeek` | `locale` (Sunday for English, Monday for Chinese) | `locale`, `monday` … `sunday` |
| `defaults.user.homeView` | `agent` | `agent`, `inbox`, `myIssues` |
| `defaults.user.displayNames` | `fullName` | `fullName`, `firstName`, `username` |
| `defaults.user.fontSize` | `default` | `small`, `default`, `large` |
| `defaults.user.notifications.email` / `desktop` | `true` | boolean |
| `defaults.user.notifications.emailFormat` | `digest` | `digest`, `immediate` |

### Server settings reference

Each `server:` key sets the variable described elsewhere on this page,
except the [file-only settings](#file-only-settings), which have none. Any
other non-secret `FLOW_*` or `OTEL_*` variable (coding sessions, security
headers, ...) goes under `server.env` by name:

```yaml
server:
  env:
    FLOW_CODING_MAX_SESSIONS: "20"
    FLOW_SECURITY_HSTS: "on"
```

<details>
<summary>All <code>server:</code> keys</summary>

| Key under `server:` | Variable | Type |
| --- | --- | --- |
| `agent.anthropicVersion` | `FLOW_AGENT_ANTHROPIC_VERSION` | text |
| `agent.baseUrl` | `FLOW_AGENT_BASE_URL` | text |
| `agent.enabled` | `FLOW_AGENT_ENABLED` | boolean |
| `agent.maxOutputTokens` | `FLOW_AGENT_MAX_OUTPUT_TOKENS` | number |
| `agent.maxToolCalls` | `FLOW_AGENT_MAX_TOOL_CALLS` | number |
| `agent.maxToolTurns` | `FLOW_AGENT_MAX_TOOL_TURNS` | number |
| `agent.media.baseUrl` | `FLOW_AGENT_MEDIA_BASE_URL` | text |
| `agent.media.timeout` | `FLOW_AGENT_MEDIA_TIMEOUT` | duration |
| `agent.media.transcribeModel` | `FLOW_AGENT_MEDIA_TRANSCRIBE_MODEL` | text |
| `agent.media.videoModel` | `FLOW_AGENT_MEDIA_VIDEO_MODEL` | text |
| `agent.model` | `FLOW_AGENT_MODEL` | text |
| `agent.nativeWebSearch` | `FLOW_AGENT_NATIVE_WEB_SEARCH` | boolean |
| `agent.protocol` | `FLOW_AGENT_PROTOCOL` | text: openai-responses, anthropic-messages, openai-chat-completions |
| `agent.reasoningEffort` | `FLOW_AGENT_REASONING_EFFORT` | text: none, minimal, low, medium, high, xhigh |
| `agent.runtime` | `FLOW_AGENT_RUNTIME` | text: inprocess, worker |
| `agent.timeout` | `FLOW_AGENT_TIMEOUT` | duration |
| `agent.toolsEnabled` | `FLOW_AGENT_TOOLS_ENABLED` | boolean |
| `agent.workerClaimTimeout` | `FLOW_AGENT_WORKER_CLAIM_TIMEOUT` | duration |
| `agent.workspaceConcurrency` | `FLOW_AGENT_WORKSPACE_CONCURRENCY` | number |
| `agent.writeTools` | `FLOW_AGENT_WRITE_TOOLS` | boolean |
| `appUrl` | `FLOW_APP_URL` | text |
| `assets.fallbackUrls` | `FLOW_ASSET_FALLBACK_URL` | list |
| `assets.peers` | `FLOW_ASSET_PEERS` | list |
| `assets.previousPath` | `FLOW_ASSET_PREVIOUS_PATH` | text |
| `assets.sharedKeepReleases` | `FLOW_ASSET_SHARED_KEEP_RELEASES` | number |
| `assets.sharedPath` | `FLOW_ASSET_SHARED_PATH` | text |
| `auth.allowedDomains` | `FLOW_AUTH_ALLOWED_DOMAINS` | list |
| `auth.autoProvision` | `FLOW_AUTH_AUTO_PROVISION` | boolean |
| `auth.disabled` | `FLOW_AUTH_DISABLED` | boolean |
| `auth.email.enabled` | `FLOW_AUTH_EMAIL_ENABLED` | boolean |
| `auth.google.clientId` | `FLOW_GOOGLE_CLIENT_ID` | text |
| `auth.google.enabled` | `FLOW_AUTH_GOOGLE_ENABLED` | boolean |
| `auth.google.redirectUrl` | `FLOW_GOOGLE_REDIRECT_URL` | text |
| `auth.oidc.clientId` | `FLOW_OIDC_CLIENT_ID` | text |
| `auth.oidc.defaultRole` | `FLOW_OIDC_DEFAULT_ROLE` | text: owner, admin, member, guest |
| `auth.oidc.displayName` | `FLOW_OIDC_DISPLAY_NAME` | text |
| `auth.oidc.enabled` | `FLOW_AUTH_OIDC_ENABLED` | boolean |
| `auth.oidc.identityClaim` | `FLOW_OIDC_IDENTITY_CLAIM` | text |
| `auth.oidc.issuerUrl` | `FLOW_OIDC_ISSUER_URL` | text |
| `auth.oidc.redirectUrl` | `FLOW_OIDC_REDIRECT_URL` | text |
| `auth.oidc.roleClaim` | `FLOW_OIDC_ROLE_CLAIM` | text |
| `auth.oidc.roleMapping` | `FLOW_OIDC_ROLE_MAPPING` | map: owner, admin, member, guest |
| `auth.oidc.scopes` | `FLOW_OIDC_SCOPES` | list |
| `auth.saml.acsUrl` | `FLOW_SAML_ACS_URL` | text |
| `auth.saml.displayName` | `FLOW_SAML_DISPLAY_NAME` | text |
| `auth.saml.enabled` | `FLOW_AUTH_SAML_ENABLED` | boolean |
| `auth.saml.entityId` | `FLOW_SAML_ENTITY_ID` | text |
| `auth.saml.metadataUrl` | `FLOW_SAML_METADATA_URL` | text |
| `database.agentTranscriptOffloadBytes` | `FLOW_AGENT_TRANSCRIPT_OFFLOAD_BYTES` | number |
| `database.connMaxLifetime` | `FLOW_DATABASE_CONN_MAX_LIFETIME` | duration |
| `database.contentCacheBytes` | `FLOW_CONTENT_CACHE_BYTES` | number |
| `database.driver` | `FLOW_DATABASE_DRIVER` | text: sqlite, postgres, postgresql, mysql |
| `database.maxIdleConns` | `FLOW_DATABASE_MAX_IDLE_CONNS` | number |
| `database.maxOpenConns` | `FLOW_DATABASE_MAX_OPEN_CONNS` | number |
| `database.maxTransactionBytes` | `FLOW_DATABASE_MAX_TRANSACTION_BYTES` | number |
| `database.migrationLockTimeout` | `FLOW_DATABASE_MIGRATION_LOCK_TIMEOUT` | duration |
| `database.path` | `FLOW_DATABASE_PATH` | text |
| `database.searchIndexMaxChars` | `FLOW_SEARCH_INDEX_MAX_CHARS` | number |
| `database.workspaceStateMaxBytes` | `FLOW_WORKSPACE_STATE_MAX_BYTES` | number |
| `environment` | `FLOW_ENV` | text |
| `httpAddr` | `FLOW_HTTP_ADDR` | text |
| `log.format` | `FLOW_LOG_FORMAT` | text: text, json |
| `log.level` | `FLOW_LOG_LEVEL` | text: debug, info, warn, error |
| `outbound.trustedCaFile` | `FLOW_TRUSTED_CA_FILE` | text |
| `outbound.trustedPrivateEndpoints` | `FLOW_TRUSTED_PRIVATE_ENDPOINTS` | list |
| `outbound.trustedPrivateNetworks` | `FLOW_TRUSTED_PRIVATE_NETWORKS` | list |
| `proxy.trustHeaders` | `FLOW_TRUST_PROXY_HEADERS` | boolean |
| `proxy.trustedProxies` | `FLOW_TRUSTED_PROXIES` | list |
| `redis.addrs` | `FLOW_REDIS_ADDRS` | list |
| `redis.cache.enabled` | `FLOW_REDIS_CACHE` | boolean |
| `redis.cache.viewer` | `FLOW_REDIS_CACHE_VIEWER` | boolean |
| `redis.cache.syncPage` | `FLOW_REDIS_CACHE_SYNC_PAGE` | boolean |
| `redis.cache.maxBytes` | `FLOW_REDIS_CACHE_MAX_BYTES` | number |
| `redis.cache.maxEntryBytes` | `FLOW_REDIS_CACHE_MAX_ENTRY_BYTES` | number |
| `redis.cache.timeout` | `FLOW_REDIS_CACHE_TIMEOUT` | duration |
| `redis.cache.ttl` | `FLOW_REDIS_CACHE_TTL` | duration |
| `redis.connectTimeout` | `FLOW_REDIS_CONNECT_TIMEOUT` | duration |
| `redis.db` | `FLOW_REDIS_DB` | number |
| `redis.dialTimeout` | `FLOW_REDIS_DIAL_TIMEOUT` | duration |
| `redis.lockTtl` | `FLOW_REDIS_LOCK_TTL` | duration |
| `redis.lockWait` | `FLOW_REDIS_LOCK_WAIT` | duration |
| `redis.minIdleConns` | `FLOW_REDIS_MIN_IDLE_CONNS` | number |
| `redis.mode` | `FLOW_REDIS_MODE` | text: disabled, standalone, cluster |
| `redis.poolSize` | `FLOW_REDIS_POOL_SIZE` | number |
| `redis.prefix` | `FLOW_REDIS_PREFIX` | text |
| `redis.readTimeout` | `FLOW_REDIS_READ_TIMEOUT` | duration |
| `redis.tls` | `FLOW_REDIS_TLS` | boolean |
| `redis.writeTimeout` | `FLOW_REDIS_WRITE_TIMEOUT` | duration |
| `auditLog.ip` | `FLOW_AUDIT_LOG_IP` | `truncated`, `full` or `off` |
| `retention.auditLogDays` | `FLOW_AUDIT_LOG_RETENTION_DAYS` | number |
| `retention.changeLogMinRows` | `FLOW_CHANGE_LOG_MIN_ROWS` | number |
| `retention.domainEventDays` | `FLOW_DOMAIN_EVENT_RETENTION_DAYS` | number |
| `retention.trashDays` | `FLOW_TRASH_RETENTION_DAYS` | number |
| `retention.workspaceDeletionDays` | `FLOW_WORKSPACE_DELETION_GRACE_DAYS` | number |
| `smtp.from` | `FLOW_SMTP_FROM` | text |
| `smtp.host` | `FLOW_SMTP_HOST` | text |
| `smtp.port` | `FLOW_SMTP_PORT` | number |
| `smtp.username` | `FLOW_SMTP_USERNAME` | text |
| `staticPath` | `FLOW_STATIC_PATH` | text |
| `storage.driver` | `FLOW_STORAGE_DRIVER` | text: local, s3 |
| `storage.localPath` | `FLOW_STORAGE_LOCAL_PATH` | text |
| `storage.s3.bucket` | `FLOW_S3_BUCKET` | text |
| `storage.s3.contentPrefix` | `FLOW_S3_CONTENT_PREFIX` | text |
| `storage.s3.endpoint` | `FLOW_S3_ENDPOINT` | text |
| `storage.s3.pathStyle` | `FLOW_S3_PATH_STYLE` | boolean |
| `storage.s3.prefix` | `FLOW_S3_PREFIX` | text |
| `storage.s3.region` | `FLOW_S3_REGION` | text |
| `storage.s3.validateOnStart` | `FLOW_S3_VALIDATE_ON_START` | boolean |
| `tts.baseUrl` | `FLOW_TTS_BASE_URL` | text |
| `tts.enabled` | `FLOW_TTS_ENABLED` | boolean |
| `tts.model` | `FLOW_TTS_MODEL` | text |
| `tts.timeout` | `FLOW_TTS_TIMEOUT` | duration |
| `tts.voice` | `FLOW_TTS_VOICE` | text |
| `webSearch.provider` | `FLOW_WEB_SEARCH_PROVIDER` | text: tavily, brave, searxng |
| `webSearch.url` | `FLOW_WEB_SEARCH_URL` | text |
| `workspaces.regionSelector` | `FLOW_WORKSPACE_REGION_SELECTOR_ENABLED` | boolean |

</details>

### File-only settings

These keys have no environment variables. Nest them under `server:` in YAML.
Helm supports all eight at the same paths without `server.`. Empty or null
chart values keep the server defaults. A key in `config.file.server` wins.
With `config.fileConfigMap.name`, set overrides in the external file instead.
The [example](#full-example) shows a subset. [Telemetry](#telemetry) has
its own YAML and Helm reference.

| Key under `server:` | Type | Default |
| --- | --- | --- |
| `storage.uploadMaxBytes` | number: 1048576 to 10737418240 | `104857600` (100 MiB) |
| `database.recordJournalCapture` | text: auto, triggers, application | `auto` |
| `database.metadataSpoolBytes` | integer bytes greater than 16 MiB | `4294967296` (4 GiB) |
| `database.authorizationStatementTimeoutMs` | integer milliseconds from 1 to 60000 | `2000` |
| `documents.requestBodyMaxBytes` | number: 1048576 to 1073741824 | derived from the metadata work budget, at least 16 MiB |
| `documents.checkpoints` | boolean | MySQL and PostgreSQL `true`, SQLite `false`. Acceptance requires [writer confirmation](document-checkpoints.md#rollout-and-rollback). |
| `documents.teamRestrictions` | boolean | `true` |
| `projects.compactProgressHistory` | boolean | `false`. [Enable after upgrading all writers](project-progress-history.md#rollout). |

#### Record journal capture (MySQL)

`server.database.recordJournalCapture` decides how MySQL records the changes
behind bounded metadata and Sync V2. With `auto`, Flow keeps an earlier choice
of application capture. Otherwise it tries triggers and can switch to recording
changes itself if permission is denied. Old triggers may still be present.
`triggers` requires permission to create triggers. `application` records changes
in the same transaction as each write. PostgreSQL and SQLite always use triggers.
With Helm, set `database.recordJournalCapture`. See the
[MySQL instructions](bounded-metadata-activation.md#mysql-without-trigger-authority)
for switching an existing database and for the way back.

#### Metadata spool size

`server.database.metadataSpoolBytes` sets the process disk budget for bounded
metadata sources and their logical scratch files. In Helm, set
`database.metadataSpoolBytes`. Size the filesystem backing `TMPDIR` for the
installed sources and scratch files during reloads. The Helm chart gives
`/tmp` a 5 GiB `storage.tmpSizeLimit`. Increase that value and any pod ephemeral
storage limit if you raise the spool budget. After loading the sources, bounded
admission checks that both the quota and the filesystem have enough room for
a second copy of the largest workspace source, with a minimum of 16 MiB.
Move any existing `FLOW_METADATA_SOURCE_DISK_BYTES` override to the YAML or
Helm setting when upgrading.

#### Authorization statement timeout

`server.database.authorizationStatementTimeoutMs` bounds live authorization
statements. The HTTP request can cancel a statement before this deadline. MySQL
also applies the time limit inside the database. Set
`database.authorizationStatementTimeoutMs` in Helm to use the same setting.
Slow request events include each measured authorization operation's table,
elapsed time, and the number of policy rows read by the application. For slow
MySQL statements, they also include the engine's rows examined when statement
history is enabled in Performance Schema and the database user can read it.

#### Upload size limit

The upload limit (`server.storage.uploadMaxBytes` in the config file, 100 MiB
by default) is the largest file Flow stores from one upload, in plain bytes:

```yaml
server:
  storage:
    uploadMaxBytes: 262144000   # 250 MiB
```

Startup fails, naming the key and its line, unless the value is a whole
number between `1048576` (1 MiB) and `10737418240` (10 GiB); forms such as
`100MB` are refused. With the Helm chart, set `storage.uploadMaxBytes`: the
chart writes it into the `config.yaml` it renders (a value `config.file` sets
itself wins). With `config.fileConfigMap`, put the key in that file instead.

The one limit applies to every upload: issue, document, comment, project and
initiative update, customer request and loop attachments, files added in the
Agent composer, prepared uploads (`POST /api/files` and the MCP
`prepare_attachment_upload` tool) and files attached from a URL. A larger file
is refused with `413` ("attachment exceeds 100 MB") or, for a prepared upload,
`400`, and nothing is kept in storage. The web app reads the limit from the
bootstrap (`uploadMaxBytes`) and refuses larger files before sending them.

Uploads stream into object storage, so the limit does not change how much
memory a request holds: local storage writes the file as it arrives, and S3
receives files over 8 MiB as a multipart upload, one 8 MiB part at a time.

Some limits stay fixed because their content is read into memory: images in
the Agent composer (2 MB), file content sent inline to the MCP
`create_attachment` tool (20 MB), files the Agent's `read_file` tool reads
(20 MB), workspace logos and application icons (5 MB), attachments copied
by a migration (20 MB) and CSV or JSON imports (20 MB).

A reverse proxy in front of Flow must accept request bodies of the same size
(for example `client_max_body_size` in nginx, or the
`nginx.ingress.kubernetes.io/proxy-body-size` annotation on an ingress-nginx
Ingress) and allow the time a large upload takes.

#### Document request size limit

Creating and updating a document (`POST /api/documents`, `PATCH
/api/documents/{id}`, and the MCP document tools) sends the document's whole
content in the request body; a save from the collaborative editor carries the
text three ways (Markdown, the rich-text tree and the collaborative state), so
its body is about three times the text. These two routes accept bodies up to
`server.documents.requestBodyMaxBytes`. The general JSON limit is 16 MiB.
Some routes have lower limits, including 256 KiB for application manifests
and 2 MiB for worker chat activities.

```yaml
server:
  documents:
    requestBodyMaxBytes: 134217728   # 128 MiB
```

Unset, the limit is the largest document one metadata operation admits under
the work budget (`FLOW_METADATA_WORK_BYTES`, by default a quarter of the
bounded-metadata memory ceiling), divided by the work a record reserves per
byte, and never less than 16 MiB: 16 MiB with the smallest 1 GiB ceiling,
more on larger replicas. A value must be a whole number between `1048576`
(1 MiB) and `1073741824` (1 GiB). With the Helm chart, set
`documents.requestBodyMaxBytes`; with `config.fileConfigMap`, put the key in
that file instead.

A body declared (`Content-Length`) over the limit is refused with `413`
("Document request body is larger than this server accepts") before it is
read; a body without `Content-Length` keeps 16 MiB. A body over 16 MiB reserves
three times its size of the metadata work budget while it is decoded; when
other work holds the budget the request answers `503` with `Retry-After` and
nothing is written. The Markdown and collaborative state are decoded from the
stream straight into the document, without another copy of the body. A
document must still fit the store's own limits (the metadata work budget and
`FLOW_DATABASE_MAX_TRANSACTION_BYTES`), and a reverse proxy in front of Flow
must accept bodies this large.

`server.documents.checkpoints` defaults to `true` on MySQL and PostgreSQL
and `false` on SQLite when omitted. In Helm, leave `documents.checkpoints`
at `null` for the database default. Set `true` to opt in or `false` on every
writer for a flag rollback. With `config.fileConfigMap`, set it in that file.
Databases without writer rollout confirmation wait for it before accepting
checkpoints. SQLite databases upgrading from migration 38 retain large
full-save packing with checkpoints off. See [Document checkpoints](document-checkpoints.md)
for the rollout, prerequisites, and binary downgrade procedure.

Set `server.projects.compactProgressHistory: true` in YAML or
`projects.compactProgressHistory: true` in Helm to enable compact writes and
online conversion of existing project histories. It defaults to `false`.
See [Project progress history](project-progress-history.md) for the retention
rules and downgrade procedure.

#### Private team documents

`server.documents.teamRestrictions` defaults to `true`. Document owners can
choose **Private** in Share for team-filed documents. The document keeps its
filing team and explicit shares.

To block new team restrictions, set the following in the YAML file. Saved
restrictions continue to apply.

```yaml
server:
  documents:
    teamRestrictions: false
```

In Helm values, set `documents.teamRestrictions: false`. With
`config.fileConfigMap`, set `server.documents.teamRestrictions` in the
external file.

### What stays out of the file

| Setting | Where it stays | Why |
| --- | --- | --- |
| Database and Redis URLs, Redis user and password, S3 keys, OAuth/OIDC client secrets, SAML private key, Agent/TTS/web search API keys, SMTP password, connector and coding secret keys, GitHub App private key, MCP credentials | Environment from a Secret (or `*_FILE`) | Secrets; the file is refused if it holds them. |
| SAML metadata XML | Environment (or `FLOW_SAML_METADATA_XML_FILE`) | It can embed signing material; the file refuses it. |
| Development-only switches (`FLOW_DEV_*`) | Environment | Never part of a production file. |
| Workspace security (2FA, admin bypass, SCIM, approved applications, MCP allow lists, HIPAA mode, spend limits) | Settings > Security / Usage | Per-workspace decisions made by its admins; a deployment-wide default would grant or remove access silently. |
| Templates, project statuses, and statuses and labels of existing workspaces | Settings, per workspace and team | Content rather than switches; new workspaces get Flow's standard set (statuses and labels: the file's `defaults.workspace` set, if any). |
| Member roles of invited people, OIDC/SCIM role mapping | Invite dialog, `server.auth.oidc.*`, Settings > SCIM | Role mapping is already a server setting; the role of an invite is chosen by the inviter. |
| Per-member time zone | The member's browser | Flow records it from the browser for Pulse delivery. |

## Chat platform

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_CHAT_PLATFORM` | `slack` | The deployment's first-class chat platform: `slack`, `lark` or `feishu`. The web app routes its chat entry points to it: the team home's connect action ("Connect Lark group"), the team's notifications page, project channel/group menus, project and initiative update settings, onboarding and the integration catalog order. Other values are logged and treated as `slack`. It does not turn any integration off. |

With the Helm chart this is `integrations.chat.platform` (`""` keeps the
server default).

## Logging

The API writes startup, request, integration, and error logs to stdout so
container runtimes and Kubernetes can collect them with `kubectl logs`. The
legacy `log.Printf` calls are also redirected to stdout during the migration to
structured logging.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error`. |
| `FLOW_LOG_FORMAT` | `text` | `text` for human-readable logs or `json` for log collectors. |
| `FLOW_SLOW_MUTATION_MS` | `500` | Log a `slow workspace mutation` warning with stage timings (lock wait, clone, load, mutate, persist, publish) when a workspace write, or the time it holds the workspace lock, exceeds this many milliseconds. `0` disables it. |
| `FLOW_COLD_SLOTS` | One per GiB, from 1 to 4 | Concurrent COLD facades per replica, each with its own decoded workspace. The 3 GiB target defaults to three slots. See the [MySQL slot control](bounded-metadata-performance.md#mysql-cold-slots). |
| `FLOW_COLD_PROJECTION_CONCURRENCY` | One per 512 MiB, from 2 to 8 | Concurrent COLD projections per replica. The 3 GiB target defaults to six slots. |

Every HTTP request receives an `X-Request-ID` response header. Flow echoes a
client-supplied ID or returns the generated one. Request completion and issue
query diagnostics use the generated ID in either case. Completion logs use the
registered route pattern for method-qualified routes.

This follows the deployment model used by [Plane](https://developers.plane.so/self-hosting/govern/environment-variables),
[Outline](https://docs.getoutline.com/s/hosting/doc/docker-7pfeLP5a8t), and
[authentik](https://docs.goauthentik.io/install-config/configuration/).
Configure OTLP in the [Telemetry](#telemetry) YAML section, which also
describes the transition from existing environment variables.

## Database

`FLOW_DATABASE_DRIVER` accepts `sqlite`, `postgres`, or `mysql`. Migrations run
automatically at startup for all three drivers.

### Metadata and sync

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_RECORD_PEER_SYNC` | `off` | `off` uses classic Redis event envelopes. `on` uses compact hints. It needs shared Redis coordination, a ready journal and a coordinated switch of all replicas. Both modes keep the journal active. |
| `FLOW_LOCAL_STORE` | `on` | The browser uses its local issue store when the server advertises support. Set `off` on every API replica to opt out. |
| `FLOW_METADATA_MEMORY_BYTES` | 70% of available RAM, with a 1 GiB floor where it fits | Uses the smaller of the cgroup limit and physical RAM, caps the target at 80% of available RAM, and honors a lower `GOMEMLIMIT`. A 1 GiB container uses about 819 MiB and a 2 GiB container uses about 1.4 GiB. See [all tier overrides](bounded-metadata.md#tuning). |

Use `server.env` in YAML or `config.env` in Helm for these variables. Quote
`"on"` and `"off"`. See [file-only settings](#file-only-settings) for the
separate disk budget and MySQL capture mode.

Remove `FLOW_BOUNDED_METADATA`, `FLOW_RECORD_JOURNAL`, `FLOW_RECORD_HYDRATION`,
`FLOW_METADATA_CATALOG`, `FLOW_SQLITE_SNAPSHOT_POOL`, `FLOW_NARROW_MUTATION_INPUTS`,
and `FLOW_NARROW_MUTATION_VERIFY` from process environments, `server.env` and Helm
environment entries. Startup on all three databases requires journal capture,
record hydration and a complete catalog. Follow
[Upgrade from an earlier version](bounded-metadata-activation.md#upgrade-from-an-earlier-version)
for the optional full scan and required MySQL trigger checks.

Remove `FLOW_SYNC_V2`, `FLOW_SYNC_MANIFEST` and `FLOW_INDEXED_READS` from
process environments, `server.env` in YAML, and Helm environment entries. Flow
ignores these overrides. Sync V2 needs a ready journal and a current
authorization epoch. Project, initiative and resource windows also need the same
`FLOW_CONNECTOR_SECRET_KEY` on all servers to protect saved list positions.
Resource windows need record hydration. Clients use the
compatibility reads when the server lacks the required capability. Replace
`FLOW_RECORD_PEER_SYNC=shadow` with `off` before upgrading.

Servers that start at the same time on one database take turns with the
startup work (schema migrations, index backfills, seed rows, built-in
applications). PostgreSQL uses a session advisory lock, MySQL a `GET_LOCK`
named after the database, and SQLite a `flock` on `<database>.startup-lock`
next to the file. MySQL and PostgreSQL use a separate connection for the lock. A server that
waited reads `schema_migrations` again once it holds the lock and skips the
work the first server did. While it waits it logs which server holds the lock
(PostgreSQL: backend pid and `flow <host> pid <pid>`; MySQL: connection id and
client host).

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_DATABASE_DRIVER` | `sqlite` | SQL dialect and driver. |
| `FLOW_DATABASE_PATH` | `data/flow.db` | SQLite file path. |
| `FLOW_DATABASE_URL` | empty | Required for PostgreSQL and MySQL. |
| `FLOW_DATABASE_MAX_OPEN_CONNS` | `20` (`1` for SQLite) | Maximum open connections in each API replica's main pool. |
| `FLOW_SQLITE_SNAPSHOT_CONNS` | `2` | Snapshot and search connections for file-backed WAL SQLite with one writer connection. Eligible databases also use a separate point-read connection. |
| `FLOW_DATABASE_MAX_IDLE_CONNS` | `5` (`1` for SQLite) | Maximum idle connections in the main pool, capped at the open limit. A negative value disables idle connections. |
| `FLOW_DATABASE_CONN_MAX_LIFETIME` | `30m` | Maximum lifetime of a pooled connection. Set it below any shorter MySQL `wait_timeout` or database proxy idle timeout. |
| `FLOW_DATABASE_MIGRATION_LOCK_TIMEOUT` | `10m` | How long a starting server waits for another one that holds the startup lock before it exits with an error naming the holder. Each waiting server spends this budget on its own, and servers after the first wait for each other in turn, so raise it when many replicas start at once on a large database. |
| `FLOW_WORKSPACE_STATE_MAX_BYTES` | `67108864` | Size limit for the serialized workspace root. Separate issue and metadata records do not count toward its size. |
| `FLOW_DATABASE_MAX_TRANSACTION_BYTES` | `33554432` | Cumulative SQL write text and parameter bytes per transaction. Exceeding the budget rolls back the transaction, even if a caller ignores the first error. Minimum 1 MiB. This is not a measurement of physical binlog bytes. |

The first change to a team's shared statuses also updates issues in that team
and in sub-teams that inherit its statuses. If the transaction exceeds the
limit, Flow returns HTTP 413 and rolls back the whole change.
Deleting a project or workflow status can also return HTTP 413 without changing anything. Move some linked issues first, including archived ones, to another project or status as appropriate.
An administrator can temporarily raise `server.database.maxTransactionBytes` (Helm `config.file.server.database.maxTransactionBytes`, or `FLOW_DATABASE_MAX_TRANSACTION_BYTES` if set), restart the API replicas, retry once, then restore the previous limit and restart the replicas again.

On MySQL and PostgreSQL, allow for each server's main pool, eight extra
connections for session and account reads and one startup lock connection.
MySQL can use two more per server to interrupt canceled checks and read
their timings. Include maintenance and other clients in `max_connections`.
Requests waiting for a full local pool use their context deadline. On MySQL, error 1040
indicates the server connection limit. A refused TCP dial indicates an
unreachable listener, and an EOF during packet reads indicates a dropped
connection. Check database uptime and container lifecycle logs when those
errors start together across replicas.

The MySQL driver checks pooled connections for liveness on checkout by
default. Flow answers a recognized connection failure during an issue read or
a workspace reload before a legacy mutation with `503` and `Retry-After: 2`.
A connection error with an uncertain commit outcome gets no `Retry-After` header.

### Database growth

Flow keeps history it no longer serves out of the database, or bounded:

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_DOMAIN_EVENT_RETENTION_DAYS` | `90` | Days the `domain_events` log keeps an event; `0` keeps every event. Values below `7` are raised to `7`, because the log is also the change log behind `/api/realtime/changes`. |
| `FLOW_CHANGE_LOG_MIN_ROWS` | `10000` | Newest changes per workspace that pruning always keeps, however old. `0` keeps only the age window. |
| `FLOW_TRASH_RETENTION_DAYS` | `30` | Days deleted items stay in "Recently deleted" before they are deleted permanently, with the attachment files nothing else uses. Minimum 1. |
| `FLOW_WORKSPACE_DELETION_GRACE_DAYS` | `30` | Days a workspace scheduled for deletion can still be restored (Cancel deletion) before it, its files and every row it owns are purged. 1 to 3650. Backups keep the data until they expire: see [Workspace deletion](operations.md#workspace-deletion). |
| `FLOW_AUDIT_LOG_RETENTION_DAYS` | `180` | Days the audit log keeps an entry; `0` keeps every entry. The default meets the six months China's Cybersecurity Law (Art. 21) requires network operators to keep logs for; set it longer when your policy or regulator asks for more. Entries older than this are deleted by the hourly maintenance pass, oldest first, and the audit chain stays verifiable (see [Audit log](operations.md#audit-log)). |
| `FLOW_AUDIT_LOG_IP` | `truncated` | How audit entries keep the client address (as `FLOW_TRUSTED_PROXIES` resolves it): `truncated` zeroes the last IPv4 octet and keeps an IPv6 /48, `full` keeps the address, `off` keeps none. Use `full` when your security policy requires the exact source address of every audited action. |
| `FLOW_AGENT_TRANSCRIPT_OFFLOAD_BYTES` | `8192` | Agent replies and tool results larger than this are stored outside the database row, with a short summary left in the row. Minimum 1024. |
| `FLOW_CONTENT_CACHE_BYTES` | `134217728` | In-process cache of recently loaded content stored outside rows (document versions, agent replies). |
| `FLOW_SEARCH_INDEX_MAX_CHARS` | `20000` | Characters of each issue and document indexed for full-text search. Text past the limit is still stored and shown but is not found by search. `0` indexes everything. |

- **Domain events and the change log.** Every persisted change gets a
  per-workspace cursor (`seq`) from a counter row in the database, so cursors
  are gap-free, ordered by commit and survive restarts, and multi-node
  deployments share them. On MySQL and PostgreSQL a change is numbered right
  after it commits, before the write's response and realtime push (concurrent
  writers then do not wait on the counter for each other's whole
  transactions); a reader that has seen a cursor never later finds a lower one.
  `GET /api/realtime/changes?since=<cursor>&limit=N` returns the changes after a
  cursor (`events`, `next`, `head`, `hasMore`), filtered and projected for the
  caller exactly like the SSE stream. `resyncRequired: true` means the cursor is
  older than retention, ahead of the head, or unparseable: reload a snapshot and
  resume from `head`. If `since` cannot be parsed and Flow cannot read `head`,
  the request returns HTTP 503. Wait for the delay in `Retry-After` before retrying.
  `/api/bootstrap` and `/api/issue-records/bootstrap` send
  the cursor they were read at in the `X-Flow-Change-Cursor` header, SSE and
  socket events carry `seq`, and the SSE `connected` event carries the head as
  `cursor`; `Last-Event-ID`/`since` on the stream also accepts a cursor (a numeric `since` replays from the durable log, so it survives restarts and ring eviction). Replayed
  events carry the persisted payload (the mutation input), not the transient
  `entity` envelope; entities the viewer may read are re-projected, and events
  that SSE turns into `workspace.resync_required` do so here too. Live,
  replayed and other replicas' events pass the same per-viewer filter: an issue
  event carries the projected issue and issue ids only, never the mutation
  input, and tells a viewer to drop an issue (`removedIssueIds`) only when they
  could read it before the change;
  documents, projects and initiatives are projected for the viewer; any other
  record (views, labels, statuses, templates, teams, pipelines, SLA and triage
  rules, customers, settings, credentials, ...) reaches only viewers who may
  read it through the API, as a bare signal (type, id, actor, plus the few
  fields clients patch locally) to reload from; a viewer who cannot read it
  gets nothing, or an anonymous signal (type only) when the change may have
  taken it out of their reach or the record is gone. Presence,
  agent task and session state (`agent_task.updated` and streaming; refetch
  agent sessions after a resume, `agent_task.replied` is logged), coding session
  state (`coding_session.*`: a numeric `since` does not replay it, so refetch open
  coding sessions after resuming that way), document collaboration
  updates, `loop_run.*`, `notification.created` and recurring-issue signals are
  not persisted and keep their own channels (no `seq`). Pruning runs hourly in
  batches of 1,000 rows and keeps events newer than the retention window and
  each workspace's newest `FLOW_CHANGE_LOG_MIN_ROWS` changes. Events written by
  an older version during a rolling upgrade have no cursor and are not served.
  Webhooks are queued from the committed event and the audit log is stored
  separately.
- **Trash.** Expired entries are purged hourly by a background job (in batches
  of 200), not only when someone opens the app. Entries deleted before the
  window was shortened are purged at the new, shorter window.
- **Document versions and agent transcripts.** Each document version's body
  (content, rich-text data and editor state) is stored outside the document's
  row; the row keeps the version's author, time, size and a key. A version
  equal to the current document refers to it instead of repeating it; the
  newest version always stays in the row. Agent conversations store long
  replies and tool results the same way (user messages and tool arguments
  stay in the row). Deleted documents in the trash share their versions'
  stored bodies. With
  `FLOW_STORAGE_DRIVER=s3` the bodies are gzip-compressed objects under
  `FLOW_S3_CONTENT_PREFIX/<workspace>/document-revisions/<document>/<version>/…`
  (and `…/agent-transcripts/<conversation>/…`); otherwise they are kept
  gzip-compressed in the `metadata_blobs` table. Rows written by earlier
  versions are converted by a resumable background migration in small
  batches. Bodies nothing refers to any more are deleted after 24 hours.
- **Loading on demand.** Starting Flow or reloading a workspace reads none of
  these bodies. They are read, through the in-process cache, only where they
  are used: document history, comparing and restoring versions, responses
  that carry whole documents (the document API, MCP document tools, exports,
  webhook payloads and the event log's previous values), opening an agent
  conversation, and the history an agent reply is generated from. Bodies that
  retained domain events refer to are kept until those events are pruned.
  Workspace data omits the bodies of older versions (`_offloaded` names
  them). [Chat history pages](api.md#agent-chat-history) return an empty
  message list and omit feedback for chats with offloaded content or stored records over 8 KiB.
  The app loads the full conversation when you open it.
- **Search.** Changing `FLOW_SEARCH_INDEX_MAX_CHARS` takes effect at the next
  start: lowering it truncates stored search text, raising it re-indexes.

MySQL and PostgreSQL reuse the space freed by pruning, but do not return it to
the operating system on their own. Run `OPTIMIZE TABLE domain_events,
workspace_metadata_records;` (MySQL) or `VACUUM FULL` (PostgreSQL) in a
maintenance window after the first cleanup to shrink the files. Use the
reports in `scripts/db-size-report/` to see where space goes
([Operations](operations.md#database-size)).

### Import writes and MySQL binary logs

Issue imports compare existing records and update only changed entities and index
entries. Replaying an identical batch does not write rows. Compatibility creation
preserves existing collection positions instead of renumbering every issue.
Label usage counts are not duplicated into stored issue payloads.
Display-only changes to referenced users, teams, statuses, projects and labels
are resolved from their authoritative records on reads. Persisted mutation events
contain the mutation input or changed fields; unchanged descriptions are not
copied into both current and previous event payloads. Webhook previous values
contain only changed fields.

Workspace metadata collections are persisted per entity or dictionary entry in
`workspace_metadata_records`. Project and initiative updates are stored per
update. CSV inputs and migration bundles have separate records, so changing a
job status does not rewrite the uploaded source. Completed CSV jobs discard
their source rows; incomplete jobs retain them for retry. Existing workspace JSON is
migrated automatically and reconstructed by the normal API; public bootstrap
response shapes remain unchanged. Back up the database before upgrading; an
older server that cannot read the new metadata records must not be started on
the migrated database. Stop old application writers during this upgrade; do not
run mixed old/new versions against the same database.

The row import storage API accepts at most 1000 records, 1 MiB per serialized
issue, and 16 MiB per batch. HTTP batch updates accept at most 1000 IDs and
deduplicate repeated IDs. CSV preview remains limited to 5000 rows and the
existing upload limit. A transaction-budget error means that the batch must be
split; committed batches remain intact. The limits bound individual operations,
not the total data a client can import over time.
An upgrade that exceeds the configured transaction budget fails without switching
the affected workspace to a partially migrated layout. Migrate that workspace
offline with a reviewed larger budget, then restore the operational limit.

For a MySQL 8.4 deployment, [deploy/mysql/binlog.cnf](../deploy/mysql/binlog.cnf)
provides an optional configuration with minimal row images, transaction
compression, a 256 MiB binlog transaction-cache ceiling and seven-day retention.
Install it through your database configuration management after checking that
replication and point-in-time recovery support the chosen image format,
compression and retention. Flow does not disable binary logging, weaken fsync,
alter global MySQL settings or purge existing logs.

The MySQL limits have different purposes: `max_binlog_size` rotates files and is
not a total disk quota; `max_binlog_cache_size` rejects oversized transactions;
`binlog_expire_logs_seconds` controls age-based expiry when automatic purge is
enabled. Even efficient writes can fill a disk during a sustained import if
retention and capacity are mismatched. Budget disk for measured binlog bytes per
imported row times the retained row volume, plus database/undo/temp space, and
pause the importer before the disk reserve is exhausted. Keep the retention
window longer than the required backup recovery period and replica outage lag.
See the [official MySQL binary log configuration reference](https://dev.mysql.com/doc/refman/8.4/en/replication-options-binary-log.html).

The opt-in regression test uses a **fresh, isolated** MySQL database and checks
fixed limits on row and binlog work with `ROW/FULL` enabled. It refuses a
database that already has tables. Remove `FLOW_ASSERT_WRITE_BOUNDS` from the
test environment. Run the test with an account that has DDL rights on that
isolated database and `REPLICATION CLIENT`.

```sh
FLOW_TEST_WRITE_MYSQL_DSN='user:password@tcp(127.0.0.1:3306)/empty_test_database?parseTime=true' \
go test ./cmd/server -run '^TestMySQLImportWriteAmplification$' -count=1 -v
```

Run from `api/`. CI also runs this check on its disposable MySQL service.

Examples:

```dotenv
FLOW_DATABASE_DRIVER=postgres
FLOW_DATABASE_URL=postgres://flow:secret@postgres:5432/flow?sslmode=require
```

```dotenv
FLOW_DATABASE_DRIVER=mysql
FLOW_DATABASE_URL=mysql://flow:secret@mysql:3306/flow?tls=true
```

`FLOW_DB_PATH` remains accepted as a fallback for existing SQLite deployments;
new deployments should use `FLOW_DATABASE_PATH`.

## New workspaces

A workspace created from the app starts with a "Getting started" tour: a
"Welcome to Flow" issue with one sub-issue per module (issues, planning,
documents, agent), each embedding its feature-tour clip, in the creator's
language (English or Simplified Chinese). The clips ship with the web build
(`docs/media/*.gif` is copied to `/tour/`), so the tour works offline and on
self-hosted deployments. Existing and imported workspaces never get it.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_WORKSPACE_TUTORIAL` | `on` | `off` (or `false`, `0`) creates new workspaces without the tutorial issues. API clients can also pass `"tutorial": false` to `POST /api/workspaces`. In the [configuration file](#configuration-file): `defaults.workspace.tutorial`. |

Other settings of new workspaces, their first team and their members (feature
switches, invite permission, estimates, cycles, language, ...) are set in the
`defaults:` section of the [configuration file](#configuration-file).

## Workspace region and data residency

Every workspace carries a region: `us`, `eu`, `uk`, `ca`, `cn`, `asia`, `jp`, `sg`, `in`, `au` or `br`. It is a
label declared when the workspace is created, from the creation form (when `FLOW_WORKSPACE_REGION_SELECTOR_ENABLED`
is on) or `FLOW_WORKSPACE_DEFAULT_REGION`. Flow stores it with the workspace, shows it in Settings › Workspace and
returns it from the API, so admins and auditors can see where the deployment is meant to keep the workspace's data.

The region does not move data and does not choose where anything is stored or processed. All workspaces of one
Flow deployment share its database, object storage, Redis, agent worker, model providers and other integrations,
wherever those run.

- `POST /api/workspaces` accepts only the listed values (in any case; stored in lower case) and answers `400`
  otherwise.
- The region cannot be changed afterwards: `PATCH /api/workspaces/{key}` accepts the current value (so clients may
  send the whole workspace back) and answers `400` for any other. There is no operator path to relabel a workspace;
  a deployment that moves to another region keeps the label its workspaces were created with.
- Workspaces created before this check may carry a value outside the list; it is shown as stored and kept.

### Keeping data in a region

Residency comes from where you deploy, not from the label. To keep a workspace's data in one region, run a Flow
deployment for that region and create the workspace there:

1. Run the API server (and, with `FLOW_AGENT_RUNTIME=worker`, the agent worker) in the region.
2. Put the database (`FLOW_DATABASE_*`), Redis (`FLOW_REDIS_URL`) and object storage (`FLOW_STORAGE_DRIVER`,
   `FLOW_S3_*`, with a bucket in the region) in the region, together with their backups and replicas.
3. Point the Flow Agent (`FLOW_AGENT_BASE_URL`), media transcription (`FLOW_AGENT_MEDIA_BASE_URL`), speech
   (`FLOW_TTS_*`), web search (`FLOW_WEB_SEARCH_PROVIDER`), the coding LLM proxy (`FLOW_CODING_LLM_*`) and the agent
   worker's model (`FLOW_WORKER_*`) at endpoints that process data in the region, or at self-hosted models there.
   Leave an endpoint unset, or turn the feature off per workspace (see [Workspace AI policy](#workspace-ai-policy)),
   where no in-region provider exists.
4. Run coding sandboxes in the region (`FLOW_CODING_REGIONS`, `FLOW_CODING_DEFAULT_REGION` pin them to labelled
   nodes).
5. Review every outbound integration a workspace enables (chat apps, GitHub/GitLab, webhooks, audit streams, SMTP,
   MCP connectors, OTLP telemetry): each sends data to its own endpoint, wherever that is.
6. Set `FLOW_WORKSPACE_DEFAULT_REGION` to the region and `FLOW_WORKSPACE_REGION_SELECTOR_ENABLED=false`, so every
   workspace created on the deployment carries the region it actually runs in.

Flow does not route one deployment's workspaces to different regions; deployments in several regions are separate
instances.

## Redis coordination and cluster mode

Redis is optional for a single Flow process and disabled by default. Enable it
when running multiple API replicas, and whenever the workspace is large enough
that SQL round-trips dominate (tens of thousands of teams or projects, or
millions of issues). Flow uses Redis for shared authentication rate limits,
cross-instance realtime events, shared presence, distributed workspace write
locks, **and a hot cache**:

- Issue records (`IssueRecord` / authorized detail) are cached by ID.
- Issue list pages, totals, and group counts are cached per query and viewer.
- Project directory pages are served from the in-memory snapshot when loaded,
  otherwise from a per-query cache.
- Workspace metadata collections (teams, projects, states, …) are stored as
  Redis hashes so replica reloads do not scan every SQL metadata row.

List pages, group counts, directory pages and the metadata copy are keyed by a
per-workspace revision that the writing transaction advances in the database,
so no replica serves them from before a committed write, even before the
writer has dropped them. Writes also bump a per-workspace generation so list
caches drop immediately; the mutated issue key is deleted so the next detail
read refills from SQL (a cached issue is served only while its version matches
the row). Cache failures never fail the request: the store falls back to SQL.

Comment and relation events retire issue query revisions even when they change
no issue record; release filter-index writes do the same. API-key and OAuth
authorization usage timestamps advance the metadata revision in their writing
transaction. Metadata migrations use the same revision-aware record writer,
so their cache drops also have no post-commit stale-read window.

Workspace-wide and fallback writes can take a distributed lock and reload
the workspace from SQL. Record writers use row locks and version checks in
their SQL transaction. Independent edits can commit concurrently.

Realtime events reach every replica's `/api/realtime/events` subscribers with
the same ids and `seq`. Each replica delivers persisted changes in `seq` order:
a change waits up to 200 ms for an earlier one still on its way from another
replica, and one that arrives later than that is replaced by
`workspace.resync_required`. Each replica keeps its own replay window, so with
Redis enabled the stream's `id:` is `<event id>~<replica tag>` and resuming it
on another replica answers `workspace.resync_required`; sticky sessions keep
reconnects cheap. Redis does not retain published messages. When a subscription
reconnects, the default mode checks the workspace list and refreshes workspaces
from the database as needed. With `FLOW_RECORD_PEER_SYNC=on`, Flow wakes
the journal readers. Both modes send `workspace.resync_required` to tell
connected clients to fetch fresh data.

Redis does not replace the primary database. Multi-instance mode requires
PostgreSQL or MySQL; startup rejects Redis with SQLite because a local SQLite
file is not a horizontally scalable source of truth.

Workspace-wide mutations serialize per workspace. Issues and discussion records are
stored separately from workspace metadata. Native issue operations update a
bounded set of rows; compatibility cascade operations can still load complete
collections. Monitor heap usage, query latency, and transaction sizes before
raising `FLOW_WORKSPACE_STATE_MAX_BYTES`. This setting does not cap the total
resident size of split metadata or issue collections.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_REDIS_MODE` | `disabled` | `disabled`, `standalone`, or `cluster`. |
| `FLOW_REDIS_URL` | empty | `redis://` or `rediss://` URL. In cluster mode, extra seed nodes can be supplied with repeated `addr` query parameters. |
| `FLOW_REDIS_ADDRS` | empty | Comma-separated standalone/cluster seed addresses when no URL is used. |
| `FLOW_REDIS_USERNAME` | empty | Redis ACL username. |
| `FLOW_REDIS_PASSWORD` | empty | Redis password; `_FILE` is supported. |
| `FLOW_REDIS_DB` | `0` | Logical DB for standalone mode. Must remain `0` for cluster mode. |
| `FLOW_REDIS_TLS` | `false` | Enable TLS when address-based configuration is used. Prefer `rediss://` with URL configuration. |

The HTTP endpoint must allow WebSocket upgrades on `/api/realtime/socket`.
Document collaboration works on one API instance without Redis. Enable Redis
standalone or cluster mode when multiple API instances must share Yjs updates,
Awareness messages, and workspace entity events.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_REDIS_PREFIX` | `flow` | Namespace for keys and channels. Share one prefix across all replicas in an environment. Use a different prefix for each environment. |
| `FLOW_REDIS_POOL_SIZE` | `40` | Maximum connections per process and cluster node. |
| `FLOW_REDIS_MIN_IDLE_CONNS` | `5` | Warm idle connections per process and cluster node. |
| `FLOW_REDIS_DIAL_TIMEOUT` | `5s` | Connection dial timeout. |
| `FLOW_REDIS_READ_TIMEOUT` | `3s` | Command read timeout. |
| `FLOW_REDIS_WRITE_TIMEOUT` | `3s` | Command write timeout. |
| `FLOW_REDIS_CONNECT_TIMEOUT` | `15s` | Time to connect to Redis at startup before Flow exits. |
| `FLOW_REDIS_LOCK_TTL` | `30s` | Renewable lease for workspace, operation and leader locks. |
| `FLOW_REDIS_LOCK_WAIT` | `5s` | Maximum wait for a workspace or operation lock. |
| `FLOW_REDIS_CACHE` | `off` | The shared result tier was slower in mixed load. Set `on` to opt in for repeated metadata search results. See [Redis cache measurements](redis-cache.md#measurements). |
| `FLOW_REDIS_CACHE_VIEWER` | `false` | `true` opts into sharing viewer memberships when the result tier is enabled. |
| `FLOW_REDIS_CACHE_SYNC_PAGE` | `false` | `true` opts into sharing eligible projected sync pages when the result tier is enabled. |
| `FLOW_REDIS_CACHE_TTL` | `5m` | Maximum lifetime of one cache entry. A Redis cache shard starts its TTL on the first insertion. |
| `FLOW_REDIS_CACHE_TIMEOUT` | `25ms` | Deadline of one cache read or write; a slower or failed Redis counts as a miss. |
| `FLOW_REDIS_CACHE_MAX_ENTRY_BYTES` | `1048576` | Largest stored entry after compression; larger results are not cached. |
| `FLOW_REDIS_CACHE_MAX_BYTES` | `67108864` | Shared result-cache admission budget per Redis namespace, including encoded values, keys and an overhead allowance. Use the same limit on all replicas. |

## Container security

The published image runs as numeric UID/GID `65532`, exposes an internal health
check, and the Compose service uses a read-only root filesystem with all Linux
capabilities dropped. Only `/app/data` and `/tmp` are writable. When upgrading an
older named volume that was created by a root-running image, adjust ownership
once before starting the new image:

```bash
docker run --rm -v flow_flow-api-data:/data alpine:3.22 chown -R 65532:65532 /data
```

Development account tokens are disabled by default. Set
`FLOW_DEV_AUTH_TOKENS=true` only in an isolated local environment.
`FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS` is likewise development only and off by
default (see [Development only: loopback GitLab](#development-only-loopback-gitlab)).

Standalone example:

```dotenv
FLOW_DATABASE_DRIVER=postgres
FLOW_DATABASE_URL=postgres://flow:secret@postgres:5432/flow?sslmode=require
FLOW_REDIS_MODE=standalone
FLOW_REDIS_URL=rediss://default:secret@redis.example.com:6379/0
```

Cluster example:

```dotenv
FLOW_DATABASE_DRIVER=postgres
FLOW_DATABASE_URL=postgres://flow:secret@postgres:5432/flow?sslmode=require
FLOW_REDIS_MODE=cluster
FLOW_REDIS_ADDRS=redis-1:6379,redis-2:6379,redis-3:6379
FLOW_REDIS_PASSWORD_FILE=/run/secrets/redis_password
FLOW_REDIS_POOL_SIZE=80
```

Cluster keys that participate in a single Lua script or transaction use Redis
hash tags so they remain in one slot. The client follows cluster redirections
and maintains a connection pool per node.

## Web assets across releases

During a rolling update between compatible releases, a replica can answer
requests for content-hashed `/assets/` files that
another release built. The layers, and what each one covers, are described in
[Rolling updates and web assets](operations.md#rolling-updates-and-web-assets).

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_STATIC_PATH` | empty | Built web app this server serves. The image sets `/app/web`. |
| `FLOW_ASSET_PREVIOUS_PATH` | empty | Assets of earlier releases carried by the image (`<path>/assets/<name>`). The image sets `/app/web-previous`. |
| `FLOW_ASSET_SHARED_PATH` | empty | Directory every release publishes its assets to at startup (`assets/`, `releases/<id>.json`) and reads missing ones from. Several replicas need a shared (ReadWriteMany) volume. |
| `FLOW_ASSET_SHARED_KEEP_RELEASES` | `5` | Releases whose files stay in the shared directory, newest publish first (at least 2). Files written in the last hour are never removed. |
| `FLOW_ASSET_PEERS` | empty | Comma-separated `host:port`. Each host resolves to the other replicas (a headless Service), which are asked for a missing file. |
| `FLOW_ASSET_FALLBACK_URL` | empty | Comma-separated base URLs where releases publish their assets; Flow fetches `<url>/assets/<name>`. Plain `http(s)` without credentials or query. |

A file that no layer has is a `404` with `Cache-Control: no-store`, never the
app's HTML. Pages are served `no-cache`, and hashed files are served
`immutable` for a year.

Image build arguments:

| Argument | Default | Description |
| --- | --- | --- |
| `PREVIOUS_RELEASE_IMAGE` | none | The image this one replaces. Its release's assets, and the releases it carried, are copied into `/app/web-previous`. |
| `CARRY_RELEASES` | `2` | How many earlier releases to carry. |

Helm:

```yaml
assets:
  peerFallback:
    enabled: true            # headless <release>-peers Service and FLOW_ASSET_PEERS
  shared:
    enabled: true            # mounts /app/assets-shared, sets FLOW_ASSET_SHARED_PATH
    existingClaim: ""        # or a chart-made <release>-assets claim:
    accessModes: [ReadWriteMany]
    size: 1Gi
    keepReleases: 5
  fallbackUrls: [https://assets.example.com/flow]
```

With more than one replica, the chart requires the shared claim to be
ReadWriteMany (or an `existingClaim`).

## Request paths

The public and coding runtime listeners check the escaped URL path before
routing, authentication, rate limits and static file handling. This check is
always on, including during startup. Configure proxies to forward the original
escaped path. Flow can only check what reaches its listener.

Encode each path value once. For example, send the label `100%ab` as
`100%25ab`. Routing and authorization use the value after one decoding pass.
An escaped slash inside an identifier stays in that identifier for routing.
The check preserves the router's doubled-slash redirect and ignores the query
string, including callback state, file signatures and SCIM filters.

For validation, Flow decodes until no escapes remain, allowing at most five
passes including the first. At each pass, only `%` followed by two hex digits
starts an escape. Other percent signs are literal. Flow rejects paths that
still contain an escape after five passes. Later passes may produce bytes
that are invalid UTF-8. Flow still checks those paths.

Every decoded form must be free of whole `.` and `..` segments, backslashes
and control characters (including NUL). Flow checks segments on both sides
of an escaped slash. No later pass may add a slash. Single and double quotes
and semicolons are allowed only on the first pass, in the stored values
listed below. Rejected requests receive HTTP 400 with JSON code `invalid_path`.

| Stored value | Where it can appear |
| --- | --- |
| Attachment filename | GET and HEAD on `/uploads/{name}` and `/api/files/signed/{name}` with an attachment or MCP storage key, plus OPTIONS with `Origin` and `Access-Control-Request-Method: GET` |
| Directory ID | `/scim/v2/{workspace}/Users/{id}` and `/scim/v2/{workspace}/Groups/{id}` |
| Team key | `/api/teams/{key}`, its settings and membership routes, and the workspace's `team/{key}` and `settings/teams/{key}` pages |
| Issue identifier ending in a number | The workspace's `issue/{identifier}` page, `/api/issue-records/{identifier}` and its context, history, related, similar and suggestions reads, and `/api/issues/{identifier}/suggestions` |
| Label name | Workspace pages under `issue-label`, `project-label` and `initiative-label` |
| Connector ID | `/api/application-policies/{id}` and its authorization, OAuth start, headers and connect routes, and `/internal/coding-runtime/mcp/{id}` |

Export downloads and coding environments use record IDs. Upload tokens,
workspace URL keys, environment variable names and Git relay repository
segments have restricted formats. They need no exception.

## Security response headers

Flow adds security headers to every response it sends: pages, static files,
API and health responses, error responses (404, 500, a missing asset chunk),
redirects such as OAuth callbacks, file downloads and SSE streams. WebSocket
upgrade responses (`101`) are left as they are. All of it is decided in one
middleware (`api/cmd/server/security_headers.go`).

| Header | Default |
| --- | --- |
| `X-Content-Type-Options` | `nosniff` |
| `Referrer-Policy` | `strict-origin-when-cross-origin` |
| `Permissions-Policy` | Allows clipboard writes, fullscreen, picture in picture, autoplay, encrypted media and passkeys for Flow itself. Fullscreen and picture in picture are also allowed for the embedded video players (YouTube, Loom, Descript, Tella, Miro). Camera, microphone, screen capture, geolocation, payment, USB, serial, HID, Bluetooth, MIDI, sensors, idle detection, local fonts, window management, clipboard reads and `browsing-topics` are turned off for Flow and every frame in it. |
| `X-Frame-Options` | `SAMEORIGIN`; `DENY` with `FLOW_SECURITY_FRAME_ANCESTORS=none`; not sent when other origins may frame Flow |
| `Content-Security-Policy` | `frame-ancestors 'self'`, always enforced. The rest of the policy is report-only until you set `FLOW_SECURITY_CSP=enforce`. |
| `Content-Security-Policy-Report-Only` | The policy below, while `FLOW_SECURITY_CSP=report-only` (the default) |
| `Cache-Control` | `no-store` (with `Pragma: no-cache`) on the OAuth token, registration, revocation and introspection endpoints |

The OAuth consent page (`/oauth/authorize`) is never framed: it always sends
`frame-ancestors 'none'` and `X-Frame-Options: DENY`, whatever
`FLOW_SECURITY_FRAME_ANCESTORS` allows for the rest of the app. Files that
people upload are served with `sandbox; default-src 'none'`, `nosniff`, and as a
download unless they are a raster image, audio, video or PDF.
| `Strict-Transport-Security` | `max-age=31536000`, only over confirmed HTTPS (see below) |

Pages and static files of the built web app (`FLOW_STATIC_PATH`) get this
policy:

```text
default-src 'self'; script-src 'self' 'sha256-<inline theme script>';
style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:;
media-src 'self' blob:; font-src 'self';
connect-src 'self' wss://<FLOW_APP_URL host> https://api.github.com;
frame-src blob: https://www.youtube-nocookie.com https://www.loom.com
  https://share.descript.com https://www.tella.tv https://miro.com;
worker-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'self';
form-action 'self'; frame-ancestors 'self'
```

- Scripts are only Flow's own bundles. The one inline script in `index.html`
  (it applies the saved theme before the bundle loads) is allowed by its
  SHA-256 hash. Flow reads the hash from `index.html` and reads it again when
  the file changes, so a rebuilt web app needs no configuration change.
  Nothing needs `'unsafe-eval'`.
- `style-src` keeps `'unsafe-inline'`. Diagrams (Mermaid and the math it
  renders), the editor, the coding-session terminal and toasts write styles
  at runtime, and none of them can take a nonce. Scripts stay strict, so
  injected markup cannot run code.
- `img-src https:` is there for pictures from other hosts: avatars from
  identity providers, workspace and customer logos, link preview images and
  images in markdown. Pasted and drawn images use `data:` and `blob:`.
- `connect-src` covers the API, realtime (SSE and the WebSocket on the app's
  own origin) and the GitHub username check in the OAuth application form.
  Uploads and object storage go through Flow (`/uploads`, `/api`), so no
  storage host is listed. OAuth, OIDC, SAML and MCP connector sign-ins are
  top-level navigations and popups, not requests from the page.
- `frame-src` lists the video players the editor embeds, plus `blob:` for the
  hidden frame PDF printing uses. A saved embed pointing anywhere else is not
  loaded. `worker-src 'self'` covers the PDF viewer's worker and the service
  worker.

API responses (`/api/`, `/uploads/`, `/mcp`, `/oauth/*`, `/scim/`) get
`default-src 'none'; base-uri 'none'; form-action 'none'` plus the same
`frame-ancestors`. When the API runs without `FLOW_STATIC_PATH` (development
with the Vite dev server), only this policy is sent, and the dev server's
pages carry none.

**A header a handler sets itself wins.** Uploaded files keep
`sandbox; default-src 'none'`, the SAML sign-in form keeps the policy the
SAML library sets, and the email unsubscribe page sends a policy that allows
only its own stylesheet. Flow adds `frame-ancestors` to such a policy when it
has none, so framing rules stay the same everywhere. It never sends the
report-only web app policy next to a handler's own policy.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_SECURITY_HEADERS` | on | `off` sends none of the headers in this section. Use it when a gateway owns them all, or as the rollback switch. |
| `FLOW_SECURITY_HEADERS_SKIP` | empty | Comma-separated headers Flow leaves to the gateway in front of it: `Content-Security-Policy`, `Permissions-Policy`, `Referrer-Policy`, `Strict-Transport-Security`, `X-Content-Type-Options`, `X-Frame-Options`. Skipping `Content-Security-Policy` also drops the report-only policy and `frame-ancestors`. |
| `FLOW_SECURITY_CSP` | `report-only` | `report-only` reports violations without blocking. `enforce` blocks them and sends the whole policy, `frame-ancestors` included, as one `Content-Security-Policy`. `off` sends only `frame-ancestors`. |
| `FLOW_SECURITY_CSP_REPORT_URI` | empty | Where browsers send violation reports (`report-uri`, plus `report-to` with a `Reporting-Endpoints` header when the endpoint is `https`, since browsers deliver Reporting API reports only over HTTPS): an `https` URL, an `http` loopback URL for local testing, or a path on Flow's origin. Flow has no collector of its own. |
| `FLOW_SECURITY_CSP_EXTRA_SOURCES` | empty | Sources added to the web app policy, as `directive source ...; directive source ...`, e.g. `connect-src https://telemetry.example.com; img-src https://cdn.example.com`. Allowed directives: `script-src`, `style-src`, `img-src`, `media-src`, `font-src`, `connect-src`, `frame-src`, `worker-src`, `manifest-src`. Startup fails on a bare `*`, on `'unsafe-eval'`, and on `'unsafe-inline'` or a scheme such as `https:` in `script-src`. |
| `FLOW_SECURITY_FRAME_ANCESTORS` | `'self'` | Who may frame Flow: `self`, `none`, or a space- or comma-separated list of `https` origins (`https://*.example.com` works; plain `http` only for loopback). Enforced in every CSP mode. |
| `FLOW_SECURITY_HSTS` | `auto` | `auto` sends `Strict-Transport-Security` only when `FLOW_APP_URL` is `https` and the request reached Flow over HTTPS. `off` never sends it. |
| `FLOW_SECURITY_HSTS_MAX_AGE` | `31536000` | Seconds. `0` tells browsers to forget an earlier policy. |
| `FLOW_SECURITY_HSTS_INCLUDE_SUBDOMAINS` | `false` | Adds `includeSubDomains`. Every subdomain of the host must then serve HTTPS. |
| `FLOW_SECURITY_HSTS_PRELOAD` | `false` | Adds `preload`. Needs `includeSubDomains` and a max-age of at least one year. Leaving the preload list takes months. |
| `FLOW_SECURITY_REFERRER_POLICY` | `strict-origin-when-cross-origin` | Any `Referrer-Policy` token. |
| `FLOW_SECURITY_PERMISSIONS_POLICY` | built in | Replaces the whole built-in `Permissions-Policy`. |
| `FLOW_TRUST_PROXY_HEADERS` | `false` | `X-Forwarded-For`, `X-Forwarded-Proto` and `X-Forwarded-Host` come from a proxy you trust. Rate limits then use the client address it reports, and HSTS, `Secure` cookies and the links Flow builds follow the scheme and host it reports. |
| `FLOW_TRUSTED_PROXIES` | empty | Comma-separated IP addresses or CIDR ranges (IPv4 or IPv6) of the proxies in front of Flow, e.g. `10.0.0.0/8,fd00::/8`. Needs `FLOW_TRUST_PROXY_HEADERS=true`. Forwarding headers are then read only from a peer in the list, and the client address is the right-most `X-Forwarded-For` entry outside it. Empty: the direct peer is the one trusted proxy. |

The Helm chart sets these from `securityHeaders`, `trustProxyHeaders` and
`trustedProxies` in `values.yaml`. It renders only the keys you set, so Flow's defaults apply
otherwise.

### HTTPS detection and trusted proxies

Flow reads `X-Forwarded-For`, `X-Forwarded-Proto` and `X-Forwarded-Host`
only when `FLOW_TRUST_PROXY_HEADERS=true` and, if `FLOW_TRUSTED_PROXIES` is
set, only when the connection comes from an address in that list. Otherwise
the headers are ignored, because any client can send them. Flow does not read
the RFC 7239 `Forwarded` header. Turn the setting on only when Flow is
reachable solely through that proxy (for example the Helm ingress with
`networkPolicy.enabled`), and list the proxy's addresses in
`FLOW_TRUSTED_PROXIES` when you know them.

Every proxy appends to these headers, so values a client sent come first and
the value the nearest proxy wrote comes last. Flow reads from the right:

- **Client address** (rate limits, new sign-in alerts): the right-most
  `X-Forwarded-For` entry that is not a trusted proxy. Without
  `FLOW_TRUSTED_PROXIES` that is the right-most entry, which the one proxy
  in front of Flow wrote. With a CDN or load balancer in front of the ingress,
  list both in `FLOW_TRUSTED_PROXIES` so Flow skips their entries. Without
  trust, it is the connection's peer address.
- **Scheme**: TLS on Flow's own listener, else the last `X-Forwarded-Proto`
  value from a trusted proxy, else the scheme of `FLOW_APP_URL` when the
  request is for `FLOW_APP_URL`'s host, else `http`. HSTS is sent only for
  TLS or a trusted `X-Forwarded-Proto` of `https`; browsers ignore HSTS on
  plain-HTTP responses.
- **Host**: the last `X-Forwarded-Host` value from a trusted proxy when it is
  a plain host and port, else the `Host` header.

The scheme and host make up the links Flow builds from a request: OAuth and
MCP metadata, SCIM locations, signed file URLs and links in agent answers.
Session cookies get `Secure` when the scheme is `https` (or with
`FLOW_COOKIE_SECURE=true`). Links in emails always use `FLOW_APP_URL`.
Because the scheme falls back to `FLOW_APP_URL`'s, links and cookies stay
`https` behind a TLS-terminating ingress even without the trust setting, as
long as `FLOW_APP_URL` is the `https` address users open.

Behind a TLS-terminating ingress, set `FLOW_TRUST_PROXY_HEADERS=true` to
have Flow send HSTS and rate limit per client, or let the ingress send HSTS
(ingress-nginx does by default) and set
`FLOW_SECURITY_HEADERS_SKIP=Strict-Transport-Security`.

### When a gateway also sets headers

Set each header in one place. If the ingress, CDN or gateway adds a header
Flow also sends, list that header in `FLOW_SECURITY_HEADERS_SKIP`. Otherwise
some proxies send both values, and browsers combine two CSPs by applying both,
so the stricter one wins. To keep Flow's CSP and add a host, use
`FLOW_SECURITY_CSP_EXTRA_SOURCES` instead of a second policy at the gateway.

### Allowing Flow in a frame

Set `FLOW_SECURITY_FRAME_ANCESTORS` to the origins of the pages that embed
Flow, for example `self https://portal.example.com`. `X-Frame-Options` is
then dropped, because it cannot name other origins, and `frame-ancestors`
decides. The session cookie is `SameSite=Lax`, so a browser does not send it
to Flow inside a frame on another site. Embedded Flow pages need their own
sign-in there or an API key flow.

### Rolling out and rolling back

1. Keep the default `report-only` and set `FLOW_SECURITY_CSP_REPORT_URI` to
   a collector. Use Flow normally for a while (editor, attachments, PDFs,
   diagrams, embeds, sign-in, the Agent, coding sessions).
2. Add a source with `FLOW_SECURITY_CSP_EXTRA_SOURCES` only when a report
   shows a legitimate use your deployment needs.
3. Set `FLOW_SECURITY_CSP=enforce`.

Each part can be turned off on its own without a rebuild:
`FLOW_SECURITY_CSP=report-only` or `off`, `FLOW_SECURITY_HSTS=off`,
`FLOW_SECURITY_FRAME_ANCESTORS=...`, `FLOW_SECURITY_HEADERS_SKIP=...`, or
`FLOW_SECURITY_HEADERS=off` for everything. HSTS stays in browsers for its
max-age after you turn it off. To withdraw it, serve
`FLOW_SECURITY_HSTS_MAX_AGE=0` over HTTPS for a while first.

Known limits of the enforced policy:

- Client-side requests to other hosts are blocked unless you add the host to
  `connect-src`. In Flow these are copying or downloading a picture from
  another site in the image viewer (copy falls back to the link), and adding
  an image pasted as a web page selection in the Agent composer.
- Images over plain `http://` from other hosts (an attachment `iconUrl` can
  be one) are not shown.
- Without `FLOW_STATIC_PATH`, the page policy comes from whatever serves the
  web app.

## Trusted private endpoints

Flow makes server-side requests to URLs that workspace members, admins and
remote servers supply: MCP connectors, webhooks, identity providers,
self-hosted GitLab. By default every such request must be HTTPS to a
**public** address: Flow resolves the host and refuses the request unless
every DNS answer is a public unicast address, so a workspace cannot use Flow
to probe the internal network or a cloud metadata service.

An enterprise that runs these services on its intranet can open **specific**
private hosts. This is an operator decision, made in the deployment's
environment (or Helm values), never by workspace members or admins, and it
opens exactly the listed hosts on the listed networks to Flow's server-side
requests:

| Variable | Helm value | Meaning |
| --- | --- | --- |
| `FLOW_TRUSTED_PRIVATE_ENDPOINTS` | `outbound.trustedPrivateEndpoints` | Comma-separated exact hosts (`hsb.haier.net`) or `*.` suffix wildcards (`*.corp.example.com`, which matches any subdomain but not `corp.example.com` itself). A bare `*`, a wildcard over a single label (`*.com`) and metadata or loopback names are refused at startup. |
| `FLOW_TRUSTED_PRIVATE_NETWORKS` | `outbound.trustedPrivateNetworks` | Comma-separated CIDRs (`10.218.0.0/16`) the trusted hosts may resolve to. Required when hosts are listed; `/0` is refused. |
| `FLOW_TRUSTED_CA_FILE` | `outbound.trustedCA` (a mounted Secret or ConfigMap) | PEM CA bundle added to the system roots, for intranet certificates issued by an enterprise PKI. TLS verification is never turned off. |

A private destination is allowed only when the URL's host matches a trusted
host pattern **and** every address it resolves to is inside a trusted
network. Whatever is listed, these stay blocked: loopback, link-local
(`169.254.0.0/16`, `fe80::/10`), cloud metadata (`169.254.169.254`,
`fd00:ec2::/32`, `100.100.100.200`, `metadata.google.internal`, …),
unspecified, multicast and broadcast addresses. Plain HTTP stays refused (the
development-only loopback switches are unchanged).

The same policy runs when a URL is saved and on every connection. Flow
resolves the host, checks every answer and dials the address it checked, so a
DNS answer that changes after the check (DNS rebinding) is checked again
rather than trusted; TLS keeps the URL's host name for SNI and certificate
verification. Redirects are checked the same way, and a request that started
at a trusted private host may only be redirected to another trusted host.
Environment proxies (`HTTPS_PROXY`) are not used for these requests, since a
proxy would resolve the destination itself.

Refusals tell the member what to do without revealing internal addresses, for
example `hsb.haier.net resolves to a private address; an operator can allow it
with FLOW_TRUSTED_PRIVATE_ENDPOINTS and FLOW_TRUSTED_PRIVATE_NETWORKS`. The
resolved addresses are written only to the server log.

Which requests honour the trusted endpoints is decided per caller:

| Honour trusted private endpoints | Public HTTPS only |
| --- | --- |
| MCP connectors (install, OAuth discovery, tool calls, URL elicitations, the coding-session MCP gateway); webhooks, application webhooks and the audit log stream; integration deliveries and integration OAuth token/revoke endpoints; enterprise identity providers (OIDC discovery, SAML metadata); self-hosted GitLab and GitHub Enterprise, member code-host links and review provider APIs. | Link previews, attachments imported from a URL and file previews: any member can paste those URLs, so they never reach the intranet. |

Example: an intranet code-search MCP server at `https://hsb.haier.net/api/mcp`
(resolving to `10.218.161.13`) with a certificate from the enterprise CA:

```dotenv
FLOW_TRUSTED_PRIVATE_ENDPOINTS=hsb.haier.net
FLOW_TRUSTED_PRIVATE_NETWORKS=10.218.0.0/16
FLOW_TRUSTED_CA_FILE=/var/run/flow/trusted-ca/ca.crt   # only if the certificate is not publicly trusted
FLOW_MCP_CREDENTIALS={"mcp-sourcebot-production":{"url":"https://hsb.haier.net/api/mcp","token":"<server token>"}}
```

```yaml
# Helm
outbound:
  trustedPrivateEndpoints: [hsb.haier.net]
  trustedPrivateNetworks: [10.218.0.0/16]
  trustedCA:
    secretName: enterprise-ca   # key ca.crt; or configMapName
```

A workspace admin then installs it (`PUT /api/application-policies` with
`{"id":"mcp-sourcebot-production","name":"Sourcebot","kind":"mcp","url":"https://hsb.haier.net/api/mcp","shared":true,"status":"approved"}`)
and, to let coding sessions use it, enables it for coding sessions (see
[MCP servers in coding sessions](#mcp-servers-in-coding-sessions)). The Flow
Pods need a network route to the host; sandboxes do not.

## Object storage

`FLOW_STORAGE_DRIVER` accepts `local` or `s3`. Objects remain private: Flow
checks workspace authorization before streaming `/uploads/:key` from either
backend.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_STORAGE_DRIVER` | `local` | Object backend. |
| `FLOW_STORAGE_LOCAL_PATH` | `data/uploads` | Local object directory. |
| `FLOW_S3_BUCKET` | empty | Required S3 bucket. |
| `FLOW_S3_REGION` | empty | Required AWS/S3 region. |
| `FLOW_S3_ENDPOINT` | AWS default | Optional MinIO/R2/S3-compatible endpoint. |
| `FLOW_S3_ACCESS_KEY_ID` | AWS chain | Static access key when not using workload identity. |
| `FLOW_S3_SECRET_ACCESS_KEY` | AWS chain | Static secret key. |
| `FLOW_S3_SESSION_TOKEN` | empty | Optional temporary credential token. |
| `FLOW_S3_PATH_STYLE` | `false` | Enable for MinIO and providers requiring path-style requests. |
| `FLOW_S3_PREFIX` | `uploads` | Key prefix inside the bucket. |
| `FLOW_S3_CONTENT_PREFIX` | `content` | Key prefix for database content kept in object storage (see [Database growth](#database-growth)). |
| `FLOW_S3_VALIDATE_ON_START` | `true` | Fail startup when the bucket or credentials cannot be accessed. |

The standard `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`,
`AWS_REGION`, `AWS_S3_BUCKET_NAME`, and `AWS_S3_ENDPOINT_URL` names are also
accepted. Flow-specific names take precedence.

The largest file one upload stores is a config-file setting, not a variable:
see [Upload size limit](#upload-size-limit).

## Secrets at rest

Credentials Flow must use in plain form are encrypted in the database with
AES-256-GCM under `FLOW_CONNECTOR_SECRET_KEY`. Each value is bound to its row,
so a ciphertext copied to another row does not decrypt. Encrypted:

| Secret | Table |
|---|---|
| Workspace integration OAuth access and refresh tokens (GitHub, GitLab, Jira, Slack, Figma and the other `/api/integrations/{provider}/oauth` providers) | `connector_secrets` |
| GitLab access tokens, members' GitHub/GitLab accounts, Google Calendar and Notion connections, MCP connector OAuth, Lark/Feishu app credentials | `connector_secrets` |
| Webhook, application webhook and audit log stream signing secrets, apps' developer tokens | `webhook_signing_secrets`, `audit_stream_secrets` |
| Coding session environment secrets and commit signing keys | own tables, under `FLOW_CODING_SECRET_KEY` (falls back to `FLOW_CONNECTOR_SECRET_KEY`) |

API keys, OAuth client secrets, SCIM tokens and sessions are stored as hashes
only. None of the values above is written to the workspace document, domain
events, exports, logs or API responses: an integration connection only
records `oauthAuthorized` and the token expiry.

| Variable | Default | Description |
|---|---|---|
| `FLOW_CONNECTOR_SECRET_KEY` | unset | 32 random bytes, base64 (`openssl rand -base64 32`). `_FILE` works. Keep it outside Git, back it up, and use the same value on every replica. A malformed value stops the server at startup. |
| `FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS` | unset | Keys that were current before a rotation, comma-separated, base64 (`_FILE` works). They only decrypt; everything new is encrypted under the current key. Not accepted in the configuration file. |

**Without a key**, Flow does not store these secrets in plain text instead:
connecting an integration with OAuth, GitLab or a chat app, creating a
webhook, rotating its secret, enabling an application webhook (or saving a
manifest that enables one) and creating the audit log stream fail with `503`
and a message naming `FLOW_CONNECTOR_SECRET_KEY`. Apps' developer tokens are
then shown once and not kept for copying again. The server logs a warning at
startup.

**Upgrading.** Older releases kept integration OAuth tokens in the workspace
document and, without a key, webhook and audit stream signing secrets in plain
text. Set `FLOW_CONNECTOR_SECRET_KEY` before upgrading:

- Data migration 1025 moves integration OAuth tokens into `connector_secrets`,
  removes them from the workspace document and removes token copies from the
  domain event history (`domain_events.previous_values`). Without a key the
  tokens cannot be encrypted, so the migration drops them: the affected
  connections show "Reconnect this integration…" and need to be connected
  again. It runs once and is safe to rerun.
- At every start Flow encrypts signing secrets that are still in plain text
  (and logs how many). Without a key they keep signing until one is set, and
  each start logs how many remain.

**Rotating the key.** No stored connection has to be reauthorized:

1. Generate a new key. Set `FLOW_CONNECTOR_SECRET_KEY` to the new key and add
   the old one to `FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS` (newest first when
   there are several). If `FLOW_CODING_SECRET_KEY` is unset, first set it to
   the old key: coding secrets are not re-encrypted by the rotation.
2. With one server, restart it. With several, every replica must be able to read
   both keys before any of them writes with the new one. First keep the old key as
   `FLOW_CONNECTOR_SECRET_KEY`, add the new key to `FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS`
   and restart every replica. Then swap them as in step 1 and restart again.
   Reads try the current key, then the previous ones.
3. At startup each replica re-encrypts everything an old key encrypted, in the
   background, with a compare-and-swap per row (replicas running it at once,
   or a concurrent token refresh, never lose a write). The log reports
   "sealed N stored secrets under the current FLOW_CONNECTOR_SECRET_KEY".
4. Keep the old key until every replica runs with the new key, one has logged that
   count and none has logged `resealing stored secrets failed`. Then remove the old key
   from `FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS` and restart. A secret that no
   configured key decrypts is reported at startup ("N stored secrets cannot be
   decrypted") and is never overwritten; add its key back to decrypt it.

Losing every key that encrypted a value makes it unreadable: integrations and
accounts must be connected again and signing secrets rotated.

## List page sizes

Public REST connections return at most 100 rows. Most other pages also
return at most 100, with smaller limits on some routes. Use the continuation
even on a short page. The following GET requests keep larger ceilings.

| Path under `/api/` | Browser session | API key or OAuth token | Reason |
| --- | ---: | ---: | --- |
| `issue-records` outside connection mode | 500 | 100 | Insights and scoped issue reads use batches of 500. |
| `projects/{id}/history`, `initiatives/{id}/history`, `documents/{id}/history` including summary | 200 | 100 | Each panel reads one consistent history window. |
| `notifications` | 500 | 100 | The Inbox reads up to 500 rows per request with the unread count. It can fetch one linked item separately. |
| `issue-records/{id}/related` | 500 | 500 | The array covers the first 500 IDs and has no cursor. |
| `workspace/audit-log` array | 1,000 | 1,000 | Settings reads the newest matching entries in sequence order within each timestamp. The array has no cursor. |
| `loops/{id}/runs/{runId}/events` | 1,000 | 1,000 | The array has no continuation flag. Readers can supply the last sequence as `after`. |
| `issue-records/search-ids` | 20,000 | 20,000 | One search returns IDs and `truncated` without a cursor. The default is 5,000. |
| `events` | 500 | 500 | Domain event consumers use batches of 500 per aggregate. |

Issue context can include 500 related issues from up to 1,000 IDs, plus
100 comments and 100 activities per page.

**Exception.** `webhooks/{id}/failures` can return more than 100 entries
without a cursor. It lists failed attempts from up to 50 deliveries plus
older failures. The counter charges 50 rows (51 points).

These sizes apply only to authorized callers. See the
[list inventory](list-pages.md) for input ranges and continuation fields.
Page sizes are fixed in code. Changing an hourly budget leaves them unchanged.

## List read limits

By default Flow **signals high volume and keeps serving lists**. The hourly
API budgets apply independently. Use list refusal to cap sustained bulk reads
on deployments where you have checked that normal use stays below the cap.

Each counted GET costs one point for the page plus one per requested row
after page defaults and caps apply. A short or empty page costs the same
as a full one. Fixed lists usually count as 100 rows, including directory
schemas, resource types and project or initiative update arrays. Update
windows count their page size, and a fragment of one update costs nothing.
Directory user and group lists with `count=0` cost one point.

Flow counts each HTTP request once, including internal retries. Startup
record and draft pages and list refreshes triggered by live events count.
Writes, HEAD requests, bootstrap endpoints, change feeds, manifests,
streams, presence, notification state and the exact badge request
`GET /api/notifications?limit=1` are excluded.

Counts span workspaces and start over every ten minutes by default.
A session or credential and its client address each signal on reaching
1,700,000 points. A shared address can signal for many signed-in users.
With `refuse: true`, only a session or credential **above** 4,200,000
points receives a list 429. Anonymous reads use a separate address
counter for both thresholds.

A screen with many Insights views open all day can approach these thresholds
during frequent refreshes within a single window. With refusal enabled,
repeated Insights refreshes can reach 429, showing a hidden tab can restart
a paused read early, and draft recovery can repeat the first page.

**Investigating a signal.** Check the `list read signal` warning for the
subject type, pages and requested rows. With telemetry enabled, alert on
increases in `flow.api.list_read.signals`. Each counter signals once per
window while retained.
An authorized workspace request that crosses the signal threshold can record a
`signal` action on `list_read` in that workspace. The audit uses the usual
actor and IP settings and identifies directory sync by connection ID.
One worker handles up to 32 pending batches, including the current one.
The worker sets a one-second deadline per batch. A database commit can
run longer. The worker logs overflow counts between batches. Shutdown
requests cancellation. When the active batch returns, the worker drops
up to 31 waiting batches and logs the number of dropped entries.

Redis coordination shares counters across servers. The list counter has a
100 ms deadline and no retries. If counting fails, the list guard lets the
request through. Without coordination each server tracks up to 200,000
subjects per window. Requests needing more space pass uncounted. A warning
about unavailable counting or capacity appears at most once per minute.

**Tuning.** The YAML defaults below correspond to
`config.file.server.listReads` in Helm. Apply the same values on all
replicas and restart them. Choose a window of 1–86,400 seconds and
positive integer thresholds up to 2,147,483,647 with `signal` below
`refusal`. Omitted or null settings keep their defaults.

```yaml
server:
  listReads:
    windowSeconds: 600
    signal: 1700000
    refusal: 4200000
    refuse: false
```

The browser test replays 20,000 issues with simulated responses. Insights
first requests counts (101 points), then falls back to 40 × 501 points.
Scrolling the list requests 200 × 101 plus 101 for its group list. Ten
tabs repeating both reads within one window cost 404,420 points across
2,420 requests. Four times that is 1,617,680 and ten times is 4,044,200.
The defaults round up to 1,700,000 and 4,200,000 respectively.

## API rate limits

Public API requests are rate limited per credential subject with leaky
buckets (see [api.md](api.md#rate-limits)). Buckets are kept in memory, or in
Redis when Redis coordination is enabled so limits hold across instances.
Browser sessions have no hourly budget by default. The separate list read limits still apply. Set
`FLOW_TRUST_PROXY_HEADERS=true` behind a trusted proxy so unauthenticated
budgets apply per client address rather than to the proxy (see
[HTTPS detection and trusted proxies](#https-detection-and-trusted-proxies)).

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_API_RATE_LIMIT` | on | `off` disables API rate limiting, including list read limits. |
| `FLOW_API_RATE_LIMIT_API_KEY_REQUESTS` / `_COMPLEXITY` | `2500` / `3000000` | Hourly budgets per user for personal API keys. |
| `FLOW_API_RATE_LIMIT_OAUTH_REQUESTS` / `_COMPLEXITY` | `5000` / `2000000` | Hourly budgets per user (or app user) and OAuth application. |
| `FLOW_API_RATE_LIMIT_UNAUTHENTICATED_REQUESTS` / `_COMPLEXITY` | `600` / `100000` | Hourly budgets per client address and public route class: MCP (`/mcp`), OAuth (`/oauth/*`, `/api/oauth/token`), upload links and signed file links each keep their own bucket, so MCP retries before a client holds a token never use up the OAuth exchange that issues it. Behind a proxy, set `FLOW_TRUST_PROXY_HEADERS` and `FLOW_TRUSTED_PROXIES` so each client gets its own address. |
| `FLOW_API_RATE_LIMIT_SESSION_REQUESTS` / `_COMPLEXITY` | `0` / `0` | Hourly budgets for browser sessions; `0` means unlimited. |
| `FLOW_API_RATE_LIMIT_AGENT_RUN_REQUESTS` | `1200` | Hourly `/mcp` request budget per agent run (worker run tokens); `0` means unlimited. |
| `FLOW_API_RATE_LIMIT_AGENT_WORKSPACE_REQUESTS` | `36000` | Hourly `/mcp` request budget shared by all agent runs of a workspace; `0` means unlimited. |
| `FLOW_API_RATE_LIMIT_AGENT_WORKSPACE_OVERRIDES` | empty | Per-workspace overrides of the agent workspace budget, e.g. `acme=100000,trial=2000`. |
| `FLOW_TOOL_CALL_CONCURRENCY` | 2 per CPU (at least 4) | Flow tool calls (MCP, agent runs, in-process agent) executing at once; more wait. Each holds a copy of the workspace metadata. `0` disables the bound. |
| `FLOW_API_MAX_COMPLEXITY` | `10000` | Largest complexity a single request may have. |
| `FLOW_FILE_URL_SIGNING_KEY` | generated | HMAC key for signed file URLs. When unset, Flow generates one and stores it in the database (shared by all instances). Changing it invalidates outstanding signed URLs. |

## Authentication

Email/password remains enabled by default. Login buttons are obtained from
`GET /api/auth/providers`; disabled providers are not rendered. New identities
can be provisioned into the default workspace, optionally restricted by email
domain.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_AUTH_EMAIL_ENABLED` | `true` | Enable registration/password login and reset. |
| `FLOW_AUTH_AUTO_PROVISION` | `false` | Create users and default workspace membership after trusted SSO. Set to `true` only when IdP users should join without an invitation. |
| `FLOW_AUTH_ALLOWED_DOMAINS` | empty | Comma-separated SSO email domains. |
| `FLOW_AUTH_GOOGLE_ENABLED` | `false` | Enable Google OIDC. |
| `FLOW_GOOGLE_CLIENT_ID` | empty | Required Google client ID. |
| `FLOW_GOOGLE_CLIENT_SECRET` | empty | Required Google secret. |
| `FLOW_GOOGLE_REDIRECT_URL` | derived | Google callback URL. |
| `FLOW_AUTH_OIDC_ENABLED` | `false` | Enable enterprise OIDC discovery. |
| `FLOW_OIDC_ISSUER_URL` | empty | Required issuer/discovery base URL. |
| `FLOW_OIDC_CLIENT_ID` | empty | Required OIDC client ID. |
| `FLOW_OIDC_CLIENT_SECRET` | empty | Required OIDC secret. |
| `FLOW_OIDC_SCOPES` | `openid profile email` | Space-separated scopes. |
| `FLOW_OIDC_DISPLAY_NAME` | `OpenID Connect` | Login button label. |
| `FLOW_OIDC_IDENTITY_CLAIM` | `sub` | Stable claim used to bind the IdP identity. Use an employee-number claim only when the IdP guarantees it is unique, immutable, and never reused. |
| `FLOW_OIDC_ROLE_CLAIM` | empty | Optional claim containing a workspace role, such as `groups`. |
| `FLOW_OIDC_ROLE_MAPPING` | empty | Optional comma-separated mappings such as `staff=admin,contractor=guest`. |
| `FLOW_OIDC_DEFAULT_ROLE` | empty | Fallback role when the claim is missing or unmapped. |
| `FLOW_AUTH_SAML_ENABLED` | `false` | Enable SAML 2.0 SP endpoints. |
| `FLOW_SAML_METADATA_URL` | empty | IdP metadata URL; alternatively use metadata XML. |
| `FLOW_SAML_METADATA_XML` | empty | Inline/file IdP metadata. |
| `FLOW_SAML_ENTITY_ID` | app URL | Service provider Entity ID. |
| `FLOW_SAML_ACS_URL` | derived | Assertion Consumer Service URL. |
| `FLOW_SAML_SP_PRIVATE_KEY` | empty | Required PEM RSA key. Prefer `_FILE`. |
| `FLOW_SAML_SP_CERTIFICATE` | empty | Required PEM SP certificate. Prefer `_FILE`. |
| `FLOW_SAML_DISPLAY_NAME` | `SAML` | Login button label. |

Google and generic OIDC use authorization code, state, nonce, PKCE, discovery,
and signed ID-token verification. OIDC identities are stored separately from
`auth_users.email`: `issuer + subject` (or the configured identity claim) is the
login key, while email is optional profile data. `LoginExternal` remains the
email-based compatibility API for email/password and existing integrations.
SAML assertions are validated against IdP metadata and mapped from standard
email/name attributes. The IdP metadata must name its `entityID`, responses
arrive by HTTP-POST (the artifact binding is refused), and each assertion must
come from that entity ID and carry a Subject with one SAML `NameID` in a user
format (unspecified, email, persistent, transient, X.509, Windows or Kerberos),
a bearer `SubjectConfirmation` and `Conditions`; SAML elements in another XML
namespace are refused.

For an enterprise IdP that exposes an immutable employee number instead of an
email address, configure for example:

```dotenv
FLOW_OIDC_SCOPES=openid profile
FLOW_OIDC_IDENTITY_CLAIM=employeeNumber
```

The token must still contain a stable `sub` fallback or the configured claim;
Flow never derives an email address from the employee number.

Workspace member and bootstrap user records include an optional `userId` for the
enterprise identity subject (for example, the configured OIDC employee-number
claim). A SCIM identifier is only used in its own workspace.
People pickers display this identifier and optional email. Internal database IDs
are hidden from profiles and mention suggestions; search still accepts both
identifiers and email. Assignment payloads continue to use the internal
`id`, so adding this profile field does not change existing relationships.

SCIM role groups and team groups are configured in the workspace settings API.
Set `scimRoleGroups` for role group display names and
`scimTeamGroupMapping` as a map from Flow team ID to IdP group display name.
SCIM pushes then add and remove managed team memberships without removing
manually assigned members.

### SCIM provisioning

Flow implements SCIM 2.0 (RFC 7643/7644) for user and group provisioning.

- **Base URL:** `https://<flow-host>/scim/v2/<workspace-url-key>` (shown with a
  copy button under Settings → Security → identity provider → SCIM
  provisioning). Okta calls it the SCIM connector base URL, Microsoft Entra ID
  the Tenant URL.
- **Authentication:** `Authorization: Bearer <token>` with a workspace SCIM
  token. Creating a token enables SCIM; tokens can be rotated and revoked, and
  the settings page shows when each was last used. Requests for another
  workspace, with a revoked token, or while SCIM is disabled are rejected.
- **Endpoints:** `ServiceProviderConfig`, `ResourceTypes` (+ `/{id}`),
  `Schemas` (+ `/{id}`), `Users` (list, create, get, `PUT`, `PATCH`, `DELETE`,
  `POST /Users/.search`), `Groups` (the same, with `POST /Groups/.search`) and
  `POST /Bulk`. `POST /.search` searches Users and Groups together (same
  `filter`, `attributes`/`excludedAttributes`, `sortBy`/`sortOrder`,
  `startIndex`/`count` as the list endpoints; Users come first by `userName`,
  then Groups by `displayName`, unless `sortBy` orders them across both).
  Password changes are not supported. Responses use
  `application/scim+json`; errors, including unknown paths (404) and methods
  (405), are SCIM error bodies with `status` as a string and an optional `scimType`
  (`invalidFilter`, `invalidValue`, `invalidSyntax`, `invalidPath`,
  `noTarget`, `uniqueness`, `tooMany`, `mutability`).
  A temporary database failure or concurrent write can return 503 with
  `Retry-After` in seconds. If Flow cannot confirm a write, the 503 omits
  that header. Read the user or group before retrying.
- **User attributes:** `userName` (use the work email; unique per workspace,
  compared case-insensitively), `externalId` (case-exact; it can be changed or
  removed, and must stay unique), `name` (`formatted`, `givenName`,
  `familyName`, `middleName`, `honorificPrefix`, `honorificSuffix`),
  `displayName`, `active`, `emails` (kept as sent; the primary, else the work,
  else the first email becomes the member's email), `title`, `nickName`,
  `userType`, `preferredLanguage`, `locale`, `timezone`, `phoneNumbers`,
  `addresses` and `roles` (write-only: `owner`, `admin`, `member`, `guest` or
  a value mapped by `scimRoleMapping`; otherwise `scimDefaultRole`). The
  enterprise extension
  (`urn:ietf:params:scim:schemas:extension:enterprise:2.0:User`:
  `employeeNumber`, `costCenter`, `organization`, `division`, `department`,
  `manager.value`/`$ref`/`displayName`) is stored and returned, listed in
  `/Schemas` and as a `schemaExtensions` entry of the User resource type. The
  member's name is `name.formatted`, else given and family name, else
  `displayName`, else `userName`. `title` becomes the member's job title, and
  `timezone` (an IANA zone) sets their Pulse delivery zone when they have not
  set one. An existing account with the same email is linked rather than
  duplicated and keeps its workspace role unless `roles` is sent.
- **Deprovisioning:** what deprovisioning does is the workspace setting
  `scimDeprovisionAction` (identity provider page › "When a user is
  deprovisioned"):
  - `suspend` (default): `active: false` and `DELETE /Users/{id}` suspend the
    member;
  - `remove`: they remove the member from the workspace the way an admin's
    removal does (team memberships end and are audited, the departure is
    recorded, assignee suggestions for them are dropped).

  Either way the account is never deleted, so its issues and comments stay
  attributed; `active: true` restores the member (with `remove`, they rejoin
  the teams linked to their SCIM groups). After `active: false` the user
  stays readable as an inactive SCIM resource. `DELETE` also ends the user's
  SCIM group memberships and SCIM-managed team memberships and makes the
  resource return 404; creating the same `externalId` again restores the same
  account and its membership. Changes to the setting are audited.
- **ETags:** Users and Groups carry a weak version (`meta.version` and the
  `ETag` header). `If-Match` on `PUT`, `PATCH` and `DELETE` answers 412 when
  the resource changed since (`*` matches any version); `If-None-Match` on a
  `GET` of one resource answers 304 when it has not.
- **Sorting:** `sortBy` and `sortOrder` (`ascending`, the default, or
  `descending`) on Users and Groups. Users sorted by `userName`,
  `displayName`, `externalId`, `emails.value`, `id`, `meta.created` or
  `meta.lastModified` are ordered by the database; any other attribute
  (`name.familyName`, `title`, enterprise attributes, …) is sorted after the
  same bounded scan as filters. Missing values sort last ascending and first
  descending.
- **Bulk:** `POST /Bulk` takes at most 1,000 operations and 1 MB (413
  beyond). `POST` operations need a `bulkId`; `bulkId:<id>` in a path or in
  data refers to the resource that operation created, and an operation that
  refers to a later one runs after it (circular or failed references answer
  409 `invalidValue`). `version` is sent as `If-Match`. `failOnErrors` stops
  after that many errors. Each operation runs through the same handler as
  the single request, with the same token, validation and audit.
- **Audit log:** user provisioning, updates (the names of the changed
  attributes, never their values), suspensions, restores, deprovisioning,
  removals, role changes, group creates, links, updates, deletes and member
  changes are audit log entries with `metadata.source` `scim` and the SCIM
  token that made them (resource types `workspace_member` and `scim_group`);
  SCIM token creation, rotation and revocation and turning SCIM on or off
  are audited too. Team membership changes keep their `team_member` entries.
- **SCIM-managed members:** while SCIM is on and the workspace has an
  unrevoked SCIM token, members with an active SCIM identity are shown as
  "Managed by SCIM" and their workspace role, name, email and status
  (suspend, activate, remove) can only change through SCIM: the members API
  answers 403 with code `SCIM_MANAGED`, and SSO role claims do not change
  their role. Their username and non-SCIM team memberships stay editable;
  team memberships a SCIM group manages stay protected (409). To manage such
  members in Flow, turn **Enable SCIM** off or revoke every SCIM token (a
  workspace admin can always do either); turning SCIM back on locks them
  again.
- **Groups:** a group whose display name matches `scimRoleGroups` (or
  `flow-owners`, `flow-admins`, `flow-guests`) sets its members' role; when a
  member is in several role groups the most recent membership wins. A group
  mapped in `scimTeamGroupMapping`, or whose `externalId` is a team ID or key,
  manages that team's membership (shown as managed by SCIM; manual members are
  never removed). Teams not linked yet are listed as groups so a directory
  can find them by name; the first `PATCH`/`PUT` to such a team's id links
  it. Deleting a linked group unlinks the team and leaves its members as
  ordinary members. Group `displayName` and non-empty `externalId` are unique.
- **Filters:** `filter` supports attribute paths (`userName`, `externalId`,
  `id`, `displayName`, `name.*`, `emails.value`, `emails[type eq "work"].value`,
  `active`, `members.value`, `members[value eq "…"]`, `meta.created`,
  `meta.lastModified`, the profile attributes and enterprise attributes such
  as `urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:department`),
  the operators `eq ne co sw ew pr gt ge lt le`, and
  `and`/`or`/`not (…)` with parentheses. Attribute names and keywords are
  case-insensitive; strings compare case-insensitively except `id`,
  `externalId` and `members.value`. An `eq` on `userName`, `externalId`, `id`,
  `emails.value` or `displayName` is answered from indexes; other user filters
  scan at most 100,000 users (`tooMany` beyond that). Invalid filters return
  400 `invalidFilter`.
- **Paging and projection:** `startIndex` (1-based) and `count` (default 100,
  maximum 100, `0` returns only `totalResults`) apply to Users and Groups.
  `attributes` and `excludedAttributes` (for example
  `excludedAttributes=members`) are honoured on reads and writes.
- **PATCH:** `op` is case-insensitive (`Add`, `Replace`, `Remove`); `replace`
  without `path` takes an object of attributes; `active` accepts booleans or
  the strings `"True"`/`"False"`; paths such as `name.givenName`,
  `emails[type eq "work"].value`, `phoneNumbers[type eq "mobile"].value` (an
  add or replace that matches no entry creates it),
  `addresses[type eq "work"].locality`, enterprise paths
  (`urn:…:enterprise:2.0:User:manager` with an id, an object, or
  `{"value": ""}` to clear it), `members` and `members[value eq "<id>"]`
  work. `remove` of `externalId`, `displayName`, `name` or a profile attribute
  clears it. `remove` of `active` unsets it without changing the member: an
  active user is not deprovisioned and a suspended user is not restored (the
  resource just stops reporting `active` until it is written again, so
  `active eq true` filters do not match it); the audit entry lists `active`
  in `changedFields` with `activeUnset: true`. To suspend, send `false`. Group member adds and removes are applied in order, are idempotent,
  and an unknown user in an add is 400 `invalidValue`.

Setup notes: in **Okta**, use a SCIM 2.0 app with HTTP Header (bearer)
authentication, set the unique identifier to the email, and enable Create,
Update and Deactivate users plus Push Groups. In **Microsoft Entra ID**, set
the provisioning mode to Automatic with the base URL as Tenant URL and the
token as Secret Token, map `userName` to the user principal name or mail, and
keep `externalId` mapped to `objectId` (or `mailNickname`). Okta deactivates
a user with `active: false` and rarely sends `DELETE`; Microsoft Entra ID
sends `active: false` when a user is disabled or soft-deleted and `DELETE`
when the user is permanently deleted. Both therefore follow the workspace's
deprovisioning setting. The default Okta and Entra attribute mappings
(title, phones, address, preferred language, locale, time zone, employee
number, department, cost center, organization, division, manager) are stored
and read back.

## Flow Agent

Flow Agent streams provider output through a unified SSE transport. It supports
OpenAI Responses, Anthropic Messages, and OpenAI-compatible Chat Completions.
The browser sends selected issue IDs to Flow; the API loads authorized workspace
context, executes enabled Flow tools server-side, and never exposes provider
credentials to the browser.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_AGENT_ENABLED` | `false` | Enable Agent chat requests. |
| `FLOW_AGENT_PROTOCOL` | `openai-responses` | `openai-responses`, `anthropic-messages`, or `openai-chat-completions`. |
| `FLOW_AGENT_BASE_URL` | `https://api.openai.com/v1` | Provider API base URL. |
| `FLOW_AGENT_API_KEY` | empty | Provider credential; `_FILE` is supported. |
| `FLOW_AGENT_MODEL` | `gpt-5-mini` | Provider model identifier. |
| `FLOW_AGENT_TIMEOUT` | `60s` | Provider request timeout: how long a request may wait for the provider's first byte, or between two chunks of a streamed answer. A streamed answer may run longer than this as long as the provider keeps sending. |
| `FLOW_AGENT_MAX_OUTPUT_TOKENS` | `4096` | Maximum output tokens per provider turn. |
| `FLOW_AGENT_MAX_TOOL_TURNS` | `40` | Model turns with tool calls one Agent chat reply or built-in agent thread run may take (4–200). When a reply reaches it, the Agent stops calling tools and answers with what it did and what is left; saying "Continue" picks up from there. Chat replies on the agent worker (`FLOW_AGENT_RUNTIME=worker`) get this budget and `FLOW_AGENT_MAX_TOOL_CALLS` from Flow, and so do built-in agent thread runs. Loop runs use `FLOW_LOOP_MAX_TURNS`. |
| `FLOW_AGENT_MAX_TOOL_CALLS` | `150` | Tool calls one Agent chat reply or built-in agent thread run may run across all its turns (at least `FLOW_AGENT_MAX_TOOL_TURNS`, at most 2000), so a model that sends many calls per turn stops at the same kind of summary. Identical calls that already failed are not run again, and a reply that keeps repeating them stops early. |
| `FLOW_AGENT_RUNTIME` | `inprocess` | Set `worker` for separately deployed agent queue workers. Set `FLOW_AGENT_WORKER_SECRET` on the API and the matching `FLOW_WORKER_SECRET` on the workers, at least 32 characters. [Upgrade both together](bounded-metadata-activation.md#what-to-stop). |
| `FLOW_AGENT_WORKER_CLAIM_TIMEOUT` | `2m` | With `FLOW_AGENT_RUNTIME=worker`: how long a chat reply waits for an agent worker to take its run (10s–24h). When no worker took it in that time (none is running, or all are busy), the run is cancelled and the reply ends with "No agent worker is available; try again or contact your admin". It also applies to the run that continues a reply after its approvals. Calls waiting for approval are rejected after 30 minutes, as in-process, and the reply goes on without them. |
| `FLOW_AGENT_ANTHROPIC_VERSION` | `2023-06-01` | Anthropic API version header. |
| `FLOW_AGENT_TOOLS_ENABLED` | `true` | Expose Flow MCP read tools to the Agent. |
| `FLOW_AGENT_WRITE_TOOLS` | `false` | Also expose write tools. Enable only when automatic mutations are acceptable. |
| `FLOW_AGENT_REASONING_EFFORT` | empty | Reasoning effort for OpenAI-compatible models: `none`, `minimal`, `low`, `medium`, `high` or `xhigh`. Empty leaves the provider default. |
| `FLOW_AGENT_NATIVE_WEB_SEARCH` | `true` | Without `FLOW_WEB_SEARCH_PROVIDER`, Flow Agent chat and comment threads search the web with the model provider's hosted search tool (OpenAI Responses `web_search`, Anthropic `web_search`). A provider that rejects the tool is detected once and search is turned off; `fetch_url` keeps working. Web access is on per workspace unless an admin turns it off in Settings (stored as the explicit `agentWebAccess` workspace setting; never set means on). On upgrade, a one-time data migration keeps web access off where the stored settings show an admin turned it off: `agentWebSearchDisabled` was saved, or web search had been turned on (the event log has a save enabling it) and the workspace's settings were saved after that. |
| `FLOW_AGENT_MEDIA_BASE_URL` | `FLOW_AGENT_BASE_URL` | OpenAI-compatible API base URL the `transcribe_media` chat tool uses for audio and video attachments. Chat gives the model images directly; every other attachment reaches it as a reference (name, type, size, id) and the model reads it with `read_file` (PDF, XLSX, DOCX, PPTX, CSV/TSV, text; parsed in-process) or `transcribe_media` (audio, video). |
| `FLOW_AGENT_MEDIA_API_KEY` | `FLOW_AGENT_API_KEY` when `FLOW_AGENT_MEDIA_BASE_URL` equals `FLOW_AGENT_BASE_URL` | Bearer credential for the media endpoint; `_FILE` is supported. The Agent key is never sent to another host, so set this when the media endpoint differs. |
| `FLOW_AGENT_MEDIA_TRANSCRIBE_MODEL` | empty | Audio model for `POST {base}/audio/transcriptions` (multipart `file`, `model`, `response_format=verbose_json`, e.g. `whisper-1`). The tool prints `[mm:ss] text` lines from the response segments. Empty: the tool answers "Media transcription is not enabled on this server." for audio. |
| `FLOW_AGENT_MEDIA_VIDEO_MODEL` | empty | Multimodal model for video, called through `POST {base}/chat/completions` with the video as a `video_url` content part (a base64 data URL; accepted by vLLM, Qwen-VL/DashScope and Gemini's OpenAI-compatible endpoint). The model describes what is visible and any on-screen text, with timestamps. Empty: the tool answers "Media transcription is not enabled on this server." for video. |
| `FLOW_AGENT_MEDIA_TIMEOUT` | `5m` | Per-request timeout for media transcription. |

```dotenv
FLOW_AGENT_ENABLED=true
FLOW_AGENT_PROTOCOL=openai-responses
FLOW_AGENT_BASE_URL=https://api.openai.com/v1
FLOW_AGENT_API_KEY=secret
FLOW_AGENT_MODEL=your-model
```

For Anthropic Messages:

```dotenv
FLOW_AGENT_PROTOCOL=anthropic-messages
FLOW_AGENT_BASE_URL=https://api.anthropic.com/v1
FLOW_AGENT_API_KEY=secret
FLOW_AGENT_MODEL=your-claude-model
```

For a legacy OpenAI-compatible endpoint, use
`FLOW_AGENT_PROTOCOL=openai-chat-completions`. Responses and Messages streams
are normalized into text, reasoning, tool-call, error, and completion events.

### Workspace AI policy

The endpoints above are configured per deployment; each workspace then decides whether its content may reach them.
One policy covers every path that sends workspace content to a model or another AI service:

- HIPAA mode on refuses AI for everyone in the workspace.
- The Flow Agent switch (Settings › AI & agents, the `ai-agent` feature flag; the older `ai` flag when `ai-agent` was
  never set) off refuses AI for everyone in the workspace.
- "Prevent guests from interacting with agents in the workspace" refuses it for guests.

| Entry point | What the model would receive | When the policy refuses |
| --- | --- | --- |
| Flow Agent chat, Lark/Feishu/Slack direct messages and group mentions (`/api/agent/*`) | Messages, workspace content the person can read, tool results, attachments | `403` `Agent access is disabled by workspace policy` |
| AI filter (`POST /api/ai/issue-filter`) | The sentence and the filter vocabulary: member names, labels, projects, cycles | Same `403`; the web app hides the AI filter in HIPAA mode and when the switch is off, and falls back to its rule-based parser on any refusal |
| Agent tool calls: `transcribe_media` (`FLOW_AGENT_MEDIA_*`), `read_file`, `web_search`, `fetch_url` | Audio and video files, file text, search terms and URLs | Each call is checked again when it runs, in chat, agent threads, loops and on the agent worker |
| Delegating an issue to the built-in agent or an installed agent application | The session's context | The session is cancelled with "Agent execution is disabled by workspace policy." |
| Agent worker runs (`FLOW_AGENT_RUNTIME=worker`) | The run's prompt | A run queued before the policy changed is failed when a worker claims it, before the worker's model sees it |
| Loop runs, loop descriptions, loop output contracts | Loop instructions and the workspace content the run reads | Runs fail as unavailable; no description is written; the output contract is not read (and is read once AI is allowed again) |
| Comment actions | The comment and its issue | No actions are suggested (checked when the comment is posted and again when the run starts) |
| Pulse summaries and audio (`FLOW_TTS_*`) | Update text | Extractive summaries; no audio |
| Triage Intelligence | The triage issue and candidate issues | Suggestions come from the built-in heuristic only |
| Coding sessions and the coding LLM proxy (`FLOW_CODING_LLM_*`) | Prompts and repository code | Starting, prompting, restarting and approving a session answer `403` with code `aiDisabledByPolicy`; each model request of a running sandbox is refused by the LLM proxy with `403` `permission_error` |

Turning AI off or HIPAA mode on takes effect at once: work that was already queued checks the policy again when it
runs. Every model call in the API server is listed with the check that covers it in
`api/cmd/server/ai_policy_test.go`; a new call without an entry fails that test.

### AI credits, usage feedback and MCP connectors

Settings › AI & agents shows the workspace's remaining AI credits on its Usage row, and Usage & limits shows them under
"Workspace credits". Credits apply to Coding sessions and Loops, the usage Flow meters in `coding_usage_records`.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_AI_INCLUDED_CREDITS_USD` | empty | Dollar amount of AI credits every workspace on this deployment includes, for example `10` or `9.99` (Helm: `integrations.aiCredits.includedUsd`). The remaining balance is this amount minus all coding-session and loop spend recorded for the workspace since it started, never below `$0.00`. Unset, empty, zero or invalid means no included credits: the balance shows `$0.00 remaining`, as in a workspace without credits. Spend limits (Usage & limits) are separate and are enforced per period. |

`GET /api/workspace/ai-credits` returns `{ includedMicros, spentMicros, remainingMicros }` (millionths of a dollar) for
any workspace member.

"Enable usage feedback" (the `usage-feedback` workspace feature flag, on by default) controls the thumbs up / down and
"Leave feedback…" controls on Flow Agent answers. While it is off the controls are hidden and the API refuses to record
a new rating or note (`403`); taking back an existing rating still works. Ratings and notes are stored with the
conversation, and workspace admins can export them without any conversation text through
`GET /api/workspace/agent-feedback` (JSON, or `?format=csv`). The loop run thumbs are not part of this switch.

"Enable MCP connectors" is on until a workspace admin turns it off. A workspace's explicit choice is stored as
`mcpConnectors` in the workspace settings; a workspace that never set it (including every workspace created before the
switch defaulted to on, whatever older `mcpConnectorsEnabled` value it stored) has connectors on. HIPAA mode always
turns connectors off whatever the choice is. The Allowed MCP connectors policy keeps applying while connectors are on.

Triage Intelligence's Behavior rows (assignee, project, label and team) take per-value rules in
`featureSettings.triageIntelligence.valueRules`: `{ kind, value, action }` with the user, project, label or team id and
`suggest`, `auto` or `hide`. A rule overrides the row's action for suggestions that point at that value; the other
values keep the row's action.

### Loop runs

For each committed bulk issue edit, a loop can start for up to 25 matching
issues, subject to the usual run limits. With more matches, that loop starts
no runs for the batch. Its history shows one skipped entry with the count.
See [bulk issue edits](verification/loops-api-contract.md#bulk-issue-edits)
for matching rules and delivery limits.

Loop runs are stored in their own tables (`loop_run_records` for each run's
state, `loop_run_events` for its append-only log); recording progress never
writes the workspace metadata. On first start after the upgrade, runs kept in
the workspace metadata by earlier versions are copied into `loop_run_records`
once (`migrateLoopRunRecords`, idempotent; about 0.7 s per 1,000 runs on MySQL)
and removed from the metadata. In-process runs renew their leases every
quarter of `FLOW_LOOP_LEASE_TTL`. Flow marks an in-process run `interrupted`
if its lease expires or a previous process on the same host still held it at startup.

Agent workers send heartbeats every 15 seconds. When a worker lease expires,
Flow cancels a stopped run. It can requeue a run if it made no writes and has
attempts left. Otherwise, the loop run is interrupted.

Exceeding a run budget fails the run with `failureReason` set to
`budget_exhausted` or `timeout`.

Both concurrency limits apply per server for in-process runs. In worker mode,
Flow counts running loops across the database, both overall and per workspace.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_LOOP_MAX_CONCURRENT_RUNS_PER_WORKSPACE` | `2` | Runs (and replies on runs) executing at once per workspace. Runs over the limit are recorded as failed. |
| `FLOW_LOOP_MAX_CONCURRENT_RUNS` | `4` | Runs executing at once across all workspaces. |
| `FLOW_LOOP_MAX_TOOL_OUTPUT_BYTES` | `49152` | Tool results sent to the model are cut to this size. |
| `FLOW_LOOP_MAX_CONTEXT_BYTES` | `786432` | Largest conversation a run may send to the model in one turn. |
| `FLOW_LOOP_MAX_TOOL_CALLS` | `80` | Tool calls per run. |
| `FLOW_LOOP_MAX_TURNS` | `24` | Model turns that may call tools; the run then has to summarize. |
| `FLOW_LOOP_RUN_TIMEOUT` | `10m` | Wall-clock limit of a run. |
| `FLOW_LOOP_LEASE_TTL` | `60s` | How long a run's lease holds without a heartbeat. |
| `FLOW_LOOP_RETRY_ATTEMPTS` | `2` | Retries of transient model-provider failures (timeouts, 429, 5xx) and of read-only tools. Changes are never retried. |
| `FLOW_LOOP_RETRY_BACKOFF` | `1s` | First retry delay; doubled for each further retry. |

## Pulse summaries and audio

Pulse summary notifications ("Daily Pulse" / "Weekly Pulse") are created by the
delivery scheduler at 06:00 in each member's time zone (the browser zone the
web app reports, else the member's first team's zone, else UTC). Opening a
summary in the Inbox generates a short summary of every update once and caches
it on the notification:

- When Flow Agent is enabled (`FLOW_AGENT_ENABLED=true`), the configured Agent
  model writes one or two sentences per update with a strict no-invention
  prompt.
- Without an Agent, or when the provider fails, Flow falls back to an
  extractive summary (the first sentences of each update) and marks the
  summary `ai: false`. A fallback caused by a provider failure is retried on a
  later open (after 10 minutes, doubling up to 6 hours, at most 5 attempts).
- Update text is sent as delimited, untrusted content; a summary is accepted
  only for the update it names, so one update cannot rewrite another's.

"Listen" reads the summary text (at most 4000 characters) aloud through an
OpenAI-compatible text-to-speech endpoint, `POST {FLOW_TTS_BASE_URL}/audio/speech`.
The MP3 is cached in the configured object store (`FLOW_STORAGE_DRIVER`), keyed
by a hash of the text, model and voice, so each summary is synthesized once.
`GET /api/pulse/capabilities` reports `{ "aiSummaries", "audio" }` so the web app
hides "Listen" when speech is disabled; the audio endpoint returns 404 then.
Workspace AI policy applies to both: in a HIPAA workspace, or when the
workspace turns AI off (Settings > Features, the `ai` feature), summaries are
extractive (`ai: false`), `capabilities` reports both as `false` and the audio
endpoint returns 404.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_TTS_ENABLED` | `false` | Enable "Listen" for Pulse summaries. |
| `FLOW_TTS_BASE_URL` | `FLOW_AGENT_BASE_URL` | OpenAI-compatible API base URL that serves `/audio/speech`. |
| `FLOW_TTS_API_KEY` | `FLOW_AGENT_API_KEY` when `FLOW_TTS_BASE_URL` equals `FLOW_AGENT_BASE_URL` | Bearer credential for the speech endpoint; `_FILE` is supported. Required when the speech endpoint is not the Agent provider: without it Flow logs a startup warning and turns "Listen" off, so the Agent key is never sent to another host. |
| `FLOW_TTS_MODEL` | `gpt-4o-mini-tts` | Speech model identifier. |
| `FLOW_TTS_VOICE` | `alloy` | Voice name passed to the speech endpoint. |
| `FLOW_TTS_TIMEOUT` | `60s` | Per-request timeout for speech synthesis. |

```dotenv
FLOW_TTS_ENABLED=true
FLOW_TTS_BASE_URL=https://api.openai.com/v1
FLOW_TTS_API_KEY=secret
FLOW_TTS_MODEL=gpt-4o-mini-tts
FLOW_TTS_VOICE=alloy
```

## Telemetry

Configure telemetry under `server.telemetry` in YAML. Backend and browser
telemetry both default to off. Flow sends OTLP/HTTP protobuf to your collector.
The Helm chart mirrors the same keys at `telemetry`.
With `config.fileConfigMap`, set `server.telemetry` in the external file.

| YAML key under `server.telemetry` | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Enable backend telemetry. |
| `endpoint` | unset | Collector base URL. Flow appends `/v1/metrics`, `/v1/traces`, and `/v1/logs`. |
| `metricsEndpoint`, `tracesEndpoint`, `logsEndpoint` | unset | Full URL for one signal. |
| `allowHttp` | `false` | Allow plaintext HTTP to non-loopback hosts. HTTP to localhost or a loopback IP is accepted. Collector URLs and this policy are validated only when telemetry is enabled. |
| `environment` | unset (`production` for legacy opt-in) | Short deployment label, such as `staging`. Flow accepts up to 40 ASCII letters, digits, hyphens or underscores, starting with a letter. The privacy scrubber drops values that look like sensitive data. |
| `headers` | `{}` | Map up to eight collector header names to absolute paths of files containing their values. In Helm, set `telemetry.existingSecret.name` and `telemetry.existingSecret.headers` (header names to Secret keys). |
| `tls.caFile`, `tls.certificateFile`, `tls.keyFile` | unset | Optional custom CA and mTLS certificate/key files. Configure the client certificate and key together. |
| `compression` | `none` | `none` or `gzip`. |
| `timeout` | `5s` | Timeout per export request, up to `1m`. |
| `sampleRate` | `0.1` | Fraction of requests and jobs traced, between `0` and `1`. Slow requests and HTTP 5xx responses also qualify within the queue limit. Metrics aggregate whenever telemetry is enabled. |
| `interval` | `15s` | Regular export interval, between `1s` and `5m`. A filling trace queue or a memory diagnostic event can trigger an earlier flush. |
| `slowRequest` | `1s` | Threshold for the slow-request event and trace, up to `10m`. Streaming connection lifetimes are excluded. |
| `frontend.enabled` | `false` | Advertise opt-in to signed-in browsers and enable authenticated same-origin intake. Requires backend telemetry and session authentication. |
| `frontend.sampleRate` | `0.1` | Fraction of page loads that collect browser measurements. |
| `diagnostics.sampleInterval` | `200ms` | Memory sampling interval, between `100ms` and `250ms`. |
| `diagnostics.thresholds` | `[0.70, 0.85, 0.95]` | Three increasing memory pressure ratios greater than `0.05` and at most `1`. |
| `diagnostics.highWater` | `0.8` | Metadata work pressure threshold, between `0.01` and `1`. |
| `diagnostics.snapshotDir` | `telemetry/` beside the configured database path | Absolute local directory for the rolling snapshot and unacknowledged crash snapshots. An explicit empty string disables persistence. Each replica needs its own directory. |
| `diagnostics.heapProfileDir` | unset | Absolute local directory for optional heap and goroutine profiles. |
| `diagnostics.heapProfileMaxBytes` | `8388608` | Per-file profile limit, between 1 and 64 MiB. |

During the deprecation window, existing telemetry variables continue to work
and produce one startup warning naming the settings. YAML choices take
precedence. Move `FLOW_TELEMETRY_ENABLED` and `OTEL_SDK_DISABLED` to `enabled`,
the shared `OTEL_EXPORTER_OTLP_ENDPOINT` to `endpoint`, and signal-specific
endpoints to `metricsEndpoint` or `tracesEndpoint`. When switching to a YAML
endpoint, configure header files and TLS alongside it. Legacy endpoints
continue to serve metrics and traces only. Set a YAML base or `logsEndpoint`
to send events. Migrate `FLOW_ENVIRONMENT` to `environment`. The migration table,
exported data, and deployment example are in [Telemetry](telemetry.md).

## GitHub/GitLab review webhooks

Code review events can be delivered to the public endpoints below. Include the
workspace key as a query parameter (or `X-Workspace-Key` header), and configure
the same `webhookSecret` on the provider connection:

```text
POST /api/integrations/github/webhook?workspace=acme
POST /api/integrations/gitlab/webhook?workspace=acme
```

GitHub uses `X-Hub-Signature-256`; GitLab uses `X-Gitlab-Token`. Flow verifies
the secret before persisting the pull/merge request and creating Inbox
notifications. The delivery ID is used for idempotency, so provider retries do
not duplicate notifications.

### Importing pull and merge requests without webhooks

When webhooks cannot reach Flow (an intranet deployment, local development, a
broken delivery), Flow can list the open pull and merge requests of
**repositories a workspace admin approved** and create or refresh their
reviews. It is **off by default** and needs two switches:

1. The server allows it: `FLOW_REVIEW_IMPORT=on`. With `off` (the default)
   nothing runs, whatever a workspace configured: no background runs, no
   **Sync now**, not even the scheduler's query.
2. A workspace admin turns it on and approves repositories under
   **Settings › Integrations › GitHub / GitLab › Import pull requests without
   webhooks** (`PATCH /api/reviews/import` with `enabled` and
   `repositories: [{provider, repository}]`, at most 100). Repositories are
   entered as `owner/name` (a GitLab project may sit in nested groups) or by
   URL. An empty list imports nothing: Flow never enumerates what a token can
   see, and a connection without an `organization` does not mean "all".

Then the import runs every `FLOW_REVIEW_IMPORT_INTERVAL` and on **Sync now**
(`POST /api/reviews/import`, workspace admins). `GET /api/reviews/import`
(workspace members, read-only) reports whether it is allowed and enabled, the
approved repositories, the limits, whether a run is in progress, the last run
(start and end, scanned, imported, updated, unchanged, failed, backed off,
writes, errors), the next run and the repositories and requests that are
backing off with their last error and retry time.

Each run is bounded and resumable:

| Limit | Value |
| --- | --- |
| Repositories read per run | 10 (in rotation; the next run continues at a cursor) |
| Open requests listed per repository | 50 (most recently updated first) |
| Requests examined per run | 200 |
| Workspace writes per run | 20 (all changed requests are one write; each full sync of files and comments is one more) |
| Pause between writes | 2 seconds |

- **Unchanged requests are skipped.** A request whose head commit, update time
  and state are unchanged since the last import is neither written nor synced.
  Files and comments are synced only for a new review or a new head commit.
- **One write and one realtime event per run** for all new and changed
  reviews (`review.imported`), plus one per review whose files and comments were
  synced; an unchanged run writes nothing and publishes nothing.
- **Failures back off.** A repository or request whose code host call fails
  (for example a GitLab `merge request diffs` HTTP 500, or 429) is retried after
  15 minutes, doubling per failure up to 6 hours; the others continue. A token
  with fewer than 100 requests left in its rate limit window, or a rate limited
  answer, ends the run until the reset.
- **One run per workspace across replicas.** A run holds a lease row in
  `review_import_state` (database migration 13; SQLite, MySQL and Postgres)
  for at most 15 minutes, so two API replicas never import the same
  workspace at once.

Imported reviews link issues whose identifier appears in the title, description
or branch and run the teams' Git automations (opened, draft, merged) with the
same team and repository rules as webhooks; they do not create Inbox
notifications. Imports and webhooks share one review per request: a review is
matched by code host and external id (or repository and number) inside the
workspace write. Reviews that are open in Flow but no longer listed are read
once, so closed and merged requests are updated (a merge request deleted on
GitLab reads as closed). Code host requests use the same credentials and
outbound policy as the review sync (see
[Trusted private endpoints](#trusted-private-endpoints)).

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_REVIEW_IMPORT` | `off` | `on` lets workspace admins turn the import on for their approved repositories. `off` turns it off for every workspace, including **Sync now**. The earlier values `auto` and `always` mean `on` (still opt-in per workspace). |
| `FLOW_REVIEW_IMPORT_INTERVAL` | `10m` | Period of the background import per workspace (a Go duration, at least `1m`). `0` turns the import off. |

With the Helm chart these are `integrations.reviewImport.mode` and
`integrations.reviewImport.interval`.

Before setting `FLOW_REVIEW_IMPORT=on` on a deployment, have a workspace admin
approve the repositories to import; workspaces that never turned the import on
are not touched.

## GitHub App

Coding sessions (see [Code hosts](#code-hosts)) use a GitHub App: only an App can mint short-lived,
repository-scoped tokens for sandboxes. The App's webhooks also feed the review
sync above, so App-created PRs show up under Reviews without an OAuth or PAT
connection. A workspace that already has a classic GitHub connection with a
webhook secret keeps syncing through that connection, and the App does not add
a second copy of the same events.

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_GITHUB_APP_ID` | empty | App id (the JWT `iss`) |
| `FLOW_GITHUB_APP_SLUG` | empty | App slug, used for the install link `https://<host>/apps/<slug>/installations/new` |
| `FLOW_GITHUB_APP_PRIVATE_KEY` (`_FILE`) | empty | PEM private key (PKCS#1 or PKCS#8). Required when `FLOW_GITHUB_APP_ID` is set |
| `FLOW_GITHUB_APP_WEBHOOK_SECRET` (`_FILE`) | empty | Webhook secret (`X-Hub-Signature-256`). Required when `FLOW_GITHUB_APP_ID` is set |
| `FLOW_GITHUB_APP_CLIENT_ID` / `FLOW_GITHUB_APP_CLIENT_SECRET` (`_FILE`) | empty | User-to-server OAuth, which lets members link their own GitHub account (see [Members' personal accounts](#members-personal-github-and-gitlab-accounts)) |
| `FLOW_GITHUB_APP_HOST` | `github.com` | GitHub Enterprise Server host |
| `FLOW_GITHUB_APP_API_URL` | `https://api.github.com`, or `https://<host>/api/v3` for GHE | REST API base |

Register the App with these settings:

- Webhook URL: `{FLOW_APP_URL}/api/integrations/github-app/webhook`.
- Setup URL, and Callback URL for user authorization: `{FLOW_APP_URL}/api/integrations/github-app/setup`.
- Permissions: Contents RW, Pull requests RW, Metadata R, Checks R, Actions R, Commit statuses R, Issues R.
- Events: installation, installation repositories, pull request, pull request review, pull request review comment, issue comment, check suite, check run, push.

Installation tokens are minted for one repository with minimal permissions.
They are cached in memory until 5 minutes before they expire and are never
persisted. Each sandbox gets its own token, which is revoked when the sandbox
stops. Members' linked GitHub accounts are described in the next section.

## Members' personal GitHub and GitLab accounts

Code hosting works at two levels. An admin connects the workspace once (the
GitHub App or a GitHub connection, a GitLab connection for gitlab.com or a
self-hosted instance); that covers repository access, sync and webhooks. Each
member can then link their own account in **Settings › Account › Connected
accounts** (the GitHub and GitLab integration pages show "Your personal
account" with a shortcut there). With a linked account Flow:

- attributes host activity to the member: PR/MR authors, requested reviewers,
  comment senders in Reviews, and commenters on coding session PRs/MRs;
- acts as the member: Reviews comments, replies, inline comments, thread
  resolution, approvals, change requests, merges and close/reopen are posted
  with the member's own token, and coding
  sessions push, commit and open their PR/MR as the member (see
  [coding-sessions-security.md](coding-sessions-security.md#member-credentials)).

Without a link Flow falls back to the workspace integration, and the action
shows who it was posted as ("Posted as @flow-bot via the workspace
integration"). The workspace credentials are tried in order: the GitHub App
installation, then the classic connection. A member token is only ever used
for that member's own actions. A member who lacks a permission on the host
(HTTP 403), or cannot see the pull request or comment (HTTP 404), is refused;
Flow does not retry with the workspace credential. A token the host rejects
as invalid (HTTP 401), or a refresh that fails, marks the account
**Reconnect** and the action falls back to the workspace.

Comments, replies, inline comments and thread resolution are saved in Flow
first and then written to the host. When the host refuses one (for example
"Your GitHub account can't make this change"), the change stays in Flow
marked "Not synced" with the error, and **Retry** sends it again as the same
member, for instance once they have been given access. Approvals, change
requests, merges and close/reopen are applied on the host first and fail
without changing Flow.

Tokens are sealed in the encrypted connector secret store
(`FLOW_CONNECTOR_SECRET_KEY` is required), never returned by the API, and
never logged. Every link flow uses a one-time server-side state with a PKCE
(S256) challenge, bound to the member who started it. Linking and unlinking
write `code_host_account.linked` / `code_host_account.unlinked` audit entries.
The routes (`/api/account/code-host-accounts…`) accept only the signed-in
member's session, not API keys.

**GitHub.** When the GitHub App has `FLOW_GITHUB_APP_CLIENT_ID` and
`FLOW_GITHUB_APP_CLIENT_SECRET`, members link through the App's user-to-server
OAuth (callback: the App's setup URL above). Turn on **Expire user
authorization tokens** in the App settings: access tokens then last 8 hours
and Flow refreshes them. Without App credentials, a classic GitHub OAuth app
from `FLOW_INTEGRATION_GITHUB_CLIENT_ID` / `_CLIENT_SECRET` is used (callback
`{FLOW_APP_URL}/api/account/code-host-accounts/oauth/callback`, scopes
`repo read:user user:email`); its tokens do not expire, so they are used only
server side (Flow's own API calls, and coding-session pushes through Flow's
git relay; never in a sandbox).

**GitLab, including self-hosted.** Members only see instances an admin
connected to the workspace (Settings › Integrations › GitLab); they never type
a host, so Flow cannot be pointed at an arbitrary server and no token is sent
anywhere else. A link is keyed by the instance URL and stops applying if the
admin points the connection at another host.

- *OAuth (preferred).* On the GitLab instance, register an application (Admin
  Area › Applications for an instance-wide one, or a group or user
  application):
  - Redirect URI: `{FLOW_APP_URL}/api/account/code-host-accounts/oauth/callback`
    (also shown on the GitLab integration page);
  - Confidential: yes; Scopes: `api` and `read_user`.

  Paste its **Application ID** and **Secret** into the GitLab integration page
  ("OAuth application for member sign-in"). The secret is stored encrypted and
  never shown again. GitLab access tokens last 2 hours; Flow refreshes them
  with this application, and revokes the token when a member unlinks.
- *Personal access token (fallback).* When no application is configured,
  members paste a personal access token with the `read_user` and `api`
  scopes. Flow validates it against `/api/v4/personal_access_tokens/self` and
  `/api/v4/user` and lists missing scopes. A personal access token stays on
  the server: Flow uses it for Reviews actions, to open MRs as the member,
  and for the member's coding-session pushes, which go through Flow's git
  relay where Flow adds the token itself. It is never handed to a coding
  sandbox (see [docs/coding-sessions-security.md](coding-sessions-security.md#member-credentials)).

Self-hosted instances on a private network must be named in
`FLOW_INTEGRATION_GITLAB_HOST` (as for the workspace connection); other hosts
must be public HTTPS addresses.

### Development only: loopback GitLab

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS` | `false` | Development only. Lets the workspace GitLab integration and members' personal GitLab links use a plain-HTTP loopback URL (`http://127.0.0.1:<port>`, `http://localhost:<port>`) while authentication stays enabled, for example to run a local GitLab or a fake one. |

Without it, a plain-HTTP loopback GitLab URL is accepted only when
`FLOW_AUTH_DISABLED=true`; otherwise GitLab must be a public HTTPS address (or
the host named in `FLOW_INTEGRATION_GITLAB_HOST`). The switch only covers
loopback addresses: private ranges such as `10.0.0.0/8`, `172.16.0.0/12`,
`192.168.0.0/16` and link-local addresses stay blocked. Flow refuses to start
with it on when `FLOW_ENV` or `FLOW_ENVIRONMENT` is `production` (or `prod`),
or when `FLOW_APP_URL` is not a localhost or loopback URL. Never set it in a
shared or production deployment.

### Personal Google Calendar and Notion connections

Settings › Account › Connected accounts has a Google Calendar and a Notion row
for each member. Both rows show "Not configured" until the operator sets the
variables below.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_GOOGLE_OAUTH_CLIENT_ID` / `FLOW_GOOGLE_OAUTH_CLIENT_SECRET` | unset | A Google OAuth client (type Web application). Authorized redirect URI: `{FLOW_APP_URL}/api/account/connections/google-calendar/callback`. Enable the Google Calendar API in the project. Needs `FLOW_CONNECTOR_SECRET_KEY`. |
| `FLOW_GOOGLE_CALENDAR_SYNC_INTERVAL` | `15m` | How often each connected member's calendar is read (5 minutes to 24 hours). |
| `FLOW_NOTION_CONNECTION_URL` | unset | HTTPS address of the Notion connection page members are sent to (the Notion connection gallery page of your link-preview connection). |
| `FLOW_DEV_GOOGLE_BASE_URL` | unset | Development only, honored only with `FLOW_AUTH_DISABLED=true` or `FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS=true`: a loopback fake that replaces Google's authorize, token, revoke, userinfo and Calendar endpoints. |

With the Helm chart these are `integrations.googleCalendar.clientId`,
`.clientSecret` (stored in the chart's Secret, or set
`FLOW_GOOGLE_OAUTH_CLIENT_SECRET` in `secrets.existingSecret`),
`.syncInterval` and `integrations.notion.connectionUrl`.
`FLOW_DEV_GOOGLE_BASE_URL` is deliberately not exposed by the chart.

**Google Calendar.** A member authorizes Flow (OAuth, PKCE, offline access) with
the scopes `openid`, `email` and
`https://www.googleapis.com/auth/calendar.events.readonly`. Flow reads only the
member's out-of-office events (`eventTypes=outOfOffice`, next 14 days, one
request per member per interval) and shows the member as out of office while
one is active (profile card, "Away" in assignee pickers). All-day events are
read as UTC. The sync is off unless the Google client and
`FLOW_CONNECTOR_SECRET_KEY` are set, reads at most 25 members a minute, backs
off exponentially (up to 6 hours) after errors, and writes to the database
only when a member's window changed. Replicas share the work through a
database claim on each connection (`personal_connections.sync_next_at`), so a
calendar is read once per interval however many replicas run. The tokens are
sealed in the connector secret store; Disconnect revokes the grant at Google
and deletes them, and a grant Google revoked turns the row into "Reconnect
needed". Link and unlink write `personal_connection.linked` /
`personal_connection.unlinked` audit entries. Google's endpoints are reached
through the outbound policy for public HTTPS addresses.

**Notion.** Notion's link previews are a connection on Notion's side: a member
pastes a Flow link into Notion and authorizes it there. The Connected accounts
row turns on previews for the member and opens `FLOW_NOTION_CONNECTION_URL`.
Flow cannot see Notion's side of the authorization, so the row says "Previews
on" (not "Connected"), reminds the member to authorize Flow in Notion, and its
menu offers "Manage in Notion" (opens the connection page again) and
Disconnect, which turns previews off. While on, `GET /api/notion/link-preview?url=` answers with the title,
status, assignee and team of an issue or project link of this deployment, as
the signed-in member (their session or the OAuth token Notion holds for them),
with the same access checks as the issue and project reads. Register the
connection with Notion as an OAuth application of Flow (Settings › API ›
OAuth applications) whose redirect URI is the one Notion gives you.

## Coding sessions

Coding sessions run an agent (Claude Code, Codex, OpenCode or Pi) in a sandbox Pod
or container and open a draft pull or merge request. The operator guide is
[docs/coding-sessions.md](coding-sessions.md); the security model is in
[docs/coding-sessions-security.md](coding-sessions-security.md) and the runbook
in [docs/coding-sessions-operations.md](coding-sessions-operations.md). The
design reference is `docs/coding-sessions-design.md` (all variables are listed
in §8). The Helm chart (`deploy/helm/flow`) maps every variable below to a
value.

Everything is off until `FLOW_CODING_ENABLED=true`; validation is strict only
then. Workspaces also need the `coding-sessions` feature flag, and the built-in
Flow agent must be on (`FLOW_AGENT_ENABLED=true`): it is the session's actor on
the issue, and starting a session without it fails with `agentUnavailable`.
Secrets accept `_FILE` variants. Durations are Go durations (`90s`, `15m`, `4h`).

### Runtime and listener

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_ENABLED` | `false` | Turn the coding-session runtime on. |
| `FLOW_CODING_PROVIDER` | `disabled` | `disabled`, `fake`, `docker` (development and CI), `kubernetes`, `opensandbox` (an [OpenSandbox](https://github.com/alibaba/OpenSandbox) deployment), or `local` (development only). See [Sandbox providers](#sandbox-providers). |
| `FLOW_CODING_RUNTIME_URL` | `FLOW_APP_URL` | URL sandboxes use to reach Flow's runtime API and LLM proxy, e.g. `http://flow.flow.svc.cluster.local:8080`. |
| `FLOW_CODING_RUNTIME_ADDR` | empty | When set (for example `:8090`), Flow serves `/internal/coding-runtime/*` and `/internal/llm-proxy/*` only on this second listener, and the main listener answers 404 for them, so a NetworkPolicy can expose just this port to sandboxes. Empty keeps them on the main listener. |
| `FLOW_CODING_INSTANCE_ID` | `flow` | `flow.dev/instance` label on every object Flow creates; orphan GC only touches this value. Give every Flow installation sharing a cluster its own id. |
| `FLOW_CODING_MAX_SESSIONS` / `FLOW_CODING_WORKSPACE_SESSIONS` | `20` / `5` | Sessions holding a sandbox (provisioning through publishing, and stopping), per installation and per workspace. Further sessions wait in `queued` until `FLOW_CODING_QUEUE_TIMEOUT`, then fail with `capacityUnavailable`. |
| `FLOW_CODING_RECONCILE_INTERVAL` | `5s` | How often the session and sandbox reconcilers lease due rows (minimum `1s`; writes wake them sooner). |
| `FLOW_CODING_GC_INTERVAL` | `5m` | Orphan GC interval. |
| `FLOW_CODING_ORPHAN_GRACE` | `10m` | Age before an object without a live row is deleted. |

### Phase timeouts and retries

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_QUEUE_TIMEOUT` | `30m` | Waiting for capacity, then `capacityUnavailable`. |
| `FLOW_CODING_APPROVAL_TIMEOUT` | `168h` | How long a session from an untrusted external source waits for a member's approval (and how long an agent question waits for an answer) before it ends with `approvalExpired`. |
| `FLOW_CODING_PROVISION_TIMEOUT` | `5m` | Resolving environment, access and snapshot. |
| `FLOW_CODING_START_TIMEOUT` | `10m` | Pod scheduling, image pull, restore and bootstrap. |
| `FLOW_CODING_SETUP_TIMEOUT` | `20m` | Clone, `mise install` and the prepare script without a snapshot. |
| `FLOW_CODING_TURN_TIMEOUT` | `1h` | One agent turn, then `turnTimeout`. |
| `FLOW_CODING_HEARTBEAT_TIMEOUT` | `2m` | Missing runner heartbeats, then `runnerLost`. |
| `FLOW_CODING_PUBLISH_TIMEOUT` | `5m` | Verifying the push and opening the draft PR/MR. |
| `FLOW_CODING_IDLE_TTL` | `15m` | A finished session keeps its sandbox warm this long. |
| `FLOW_CODING_STOP_GRACE` | `1m` | Time the harness gets after SIGINT on stop; the provider's SIGTERM → SIGKILL grace is this plus 30s so the runner can still commit and push work in progress. Stuck Pods are force-deleted after twice that. |
| `FLOW_CODING_MAX_SESSION_DURATION` | `4h` | Pod `activeDeadlineSeconds` and the cumulative running cap (`sessionTimeout`). |
| `FLOW_CODING_TOKEN_GRACE` | `5m` | Sandbox token lifetime beyond the sandbox deadline. |
| `FLOW_CODING_PROVISION_RETRIES` | `3` | Retries of transient provisioning failures. |
| `FLOW_CODING_START_RETRIES` | `2` | New sandboxes tried when a start fails; each retry uses a new sandbox id. |
| `FLOW_CODING_PUBLISH_RETRIES` | `5` | Retries of transient PR/MR failures. |

Each phase ends with the error code listed in the design (§4.1). Retries of
transient failures back off 2s·2ⁿ, at most 1 minute. Heartbeat timeouts count
from the later of the last heartbeat and the Flow process start, so a Flow
restart never marks runners lost. Snapshot builds have their own timeout and
retries (see [Environments and snapshots](#environments-and-snapshots)), and the
debug terminal its own lifetime.

### Metering and spend limits

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_RUNTIME_PRICES` | `small=0.10,medium=0.20,large=0.40` | USD per sandbox-hour by size, recorded in `coding_usage_records`. Runtime is billed in 5-minute increments while a sandbox runs and to the second when it ends; warm-pool sandboxes are not billed. |

LLM tokens are priced by `FLOW_CODING_MODEL_PRICES` (see
[LLM proxy and models](#llm-proxy-and-models)).

Settings › Usage & limits spend limits (workspace, per-user and per-loop, daily/weekly/monthly resets with the
configured reset hour, weekday and month day, computed in UTC, plus per-user and per-loop overrides) are enforced at
session start, at every follow-up turn, by the LLM proxy per request (30-second cached decision) and after every metered
usage record. A session over its limit ends with `quotaExceeded`; loop sessions count against the loop limit and the
workspace limit, other sessions against the creator's limit and the workspace limit. An override of 0 inherits the
default limit.

### Sandbox providers

Coding sessions run in sandboxes created by `FLOW_CODING_PROVIDER`:

- `kubernetes`: one bare Pod per sandbox in `FLOW_CODING_K8S_NAMESPACE`, plus a
  token Secret (`flow-cs-<id>-token`, mounted as a file, owned by the Pod), a
  workspace PVC (`flow-ws-<id>`) when PVC workspaces are used, and two
  namespace-wide NetworkPolicies (`flow-sandbox-default-deny`,
  `flow-sandbox-egress`) when `FLOW_CODING_K8S_NETWORK_POLICY=true`. Flow uses the
  kubeconfig at `FLOW_CODING_K8S_KUBECONFIG`, otherwise the in-cluster service
  account; it never reads the default kubeconfig. Pods satisfy the restricted Pod
  Security Standard (uid 1000, no privilege escalation, all capabilities dropped,
  seccomp `RuntimeDefault`, read-only root filesystem, no service-account token,
  no hostPath).
- `docker`: one container per sandbox through the Engine API at
  `FLOW_CODING_DOCKER_HOST` (`unix://`, `tcp://`, `http(s)://`), on the internal
  network `FLOW_CODING_DOCKER_NETWORK`, with `FLOW_CODING_DOCKER_RUNTIME` as
  `--runtime`. The token is written into a per-sandbox volume through the archive
  API of a short-lived helper container that mounts only that volume (the
  read-only sandbox container itself refuses archive copies on daemons with the
  containerd image store, such as Docker Desktop), so remote daemons work.
  `volumesnapshot` is not supported.
- `opensandbox`: one [OpenSandbox](https://github.com/alibaba/OpenSandbox)
  sandbox per Flow sandbox, created through the lifecycle server at
  `FLOW_CODING_OPENSANDBOX_URL` (API specs of release `1.1.0`). Flow finds its
  sandboxes by metadata (the `flow.dev/*` labels), uploads the sandbox token
  through execd to `FLOW_CODING_OPENSANDBOX_TOKEN_PATH` and starts `flow-runner`
  as an execd background command, whose exit code is the sandbox's result. The
  container runtime (gVisor, Kata), node placement and quotas are OpenSandbox's
  server configuration; Flow needs no Kubernetes RBAC. `volumesnapshot` is not
  supported (archives are). See
  [OpenSandbox](coding-sessions-operations.md#opensandbox) for the in-cluster
  deployment.
- `local` (development only, never production): each sandbox is a process on
  Flow's host, started as `<FLOW_CODING_LOCAL_COMMAND> <mode>` (preceded by
  `<FLOW_CODING_LOCAL_COMMAND> restore` when a snapshot archive is restored). The
  launcher must isolate the runner itself (bubblewrap, Landlock, a VM); Flow adds no
  resource limits, network policy, exec or debug terminal. Its environment is the
  container runner environment (`FLOW_TOKEN_FILE=/var/run/flow/token`,
  `HOME=/home/flow`, …) plus the host paths it must map or pass on:
  `FLOW_LOCAL_TOKEN_FILE` (mode 0600), `FLOW_LOCAL_HOME_DIR` and
  `FLOW_LOCAL_WORKSPACE_DIR`; nothing of Flow's own environment is inherited. A
  launcher without a mount namespace sets `FLOW_TOKEN_FILE`, `HOME` and
  `FLOW_WORKSPACE_DIR` to those paths; the runner then renames snapshot archives to
  and from the container layout. Sandboxes do not survive a Flow restart.
- `fake` (tests) and `disabled`.

#### Image, sizes, regions and warm pool

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_IMAGE` | `ghcr.io/leozhengliu-pixel/flow-sandbox:latest` | Sandbox image. Pin a digest in production. |
| `FLOW_CODING_IMAGE_PULL_POLICY` | `IfNotPresent` | Kubernetes image pull policy. |
| `FLOW_CODING_IMAGE_PULL_SECRETS` | empty | CSV of Secret names in the sandbox namespace. |
| `FLOW_CODING_SIZE_SMALL` | `cpu=1,memory=8Gi,ephemeral=20Gi,pids=4096` | Limits of the small size. |
| `FLOW_CODING_SIZE_MEDIUM` | `cpu=2,memory=16Gi,ephemeral=40Gi,pids=8192` | Limits of the medium size. |
| `FLOW_CODING_SIZE_LARGE` | `cpu=4,memory=32Gi,ephemeral=80Gi,pids=16384` | Limits of the large size. |
| `FLOW_CODING_WORKSPACE_SIZE` | `20Gi` | Workspace PVC size or emptyDir `sizeLimit`. |
| `FLOW_CODING_CPU_REQUEST_RATIO` | `1` | Requests = limits × ratio, in (0, 1]. `1` gives Guaranteed QoS. |
| `FLOW_CODING_REGIONS` | empty | CSV of region names; empty disables region pinning. Pinning uses required node affinity. |
| `FLOW_CODING_REGION_LABEL` | `topology.kubernetes.io/region` | Node label matched by region pinning. |
| `FLOW_CODING_DEFAULT_REGION` | empty | Region used when the workspace pins none. |
| `FLOW_CODING_WARM_POOL` | empty | Unbound sandboxes kept per size (and per region), e.g. `small=2,medium=1`. |
| `FLOW_CODING_WARM_POOL_MAX_AGE` | `1h` | Warm sandboxes are recycled after this age. |

PID limits are not a Pod field: sandboxes receive `FLOW_PIDS_LIMIT` (from the
size) for the runner's `ulimit -u`; configure kubelet `podPidsLimit` on the
sandbox node pool as well. The docker provider sets `PidsLimit`.

#### Kubernetes provider

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_K8S_KUBECONFIG` | empty | Kubeconfig path; empty uses the in-cluster ServiceAccount. |
| `FLOW_CODING_K8S_NAMESPACE` | `flow-sandboxes` | Namespace for every sandbox object. |
| `FLOW_CODING_K8S_RUNTIME_CLASS` | empty | `runtimeClassName` (e.g. `gvisor`, `kata`); empty uses runc. |
| `FLOW_CODING_K8S_HOST_USERS` | `true` | `false` sets `hostUsers: false` (user namespaces). |
| `FLOW_CODING_K8S_STORAGE_CLASS` | empty | StorageClass of workspace PVCs. |
| `FLOW_CODING_K8S_WORKSPACE_VOLUME` | `auto` | `auto` (PVC for volumesnapshot, emptyDir for archive), `pvc` or `emptyDir`. |
| `FLOW_CODING_K8S_NODE_SELECTOR` | empty | `k=v,k2=v2`, e.g. `flow.dev/pool=sandbox`. |
| `FLOW_CODING_K8S_TOLERATIONS` | empty | CSV in taint syntax `key[=value]:Effect`. |
| `FLOW_CODING_K8S_SERVICE_ACCOUNT` | `flow-sandbox` | ServiceAccount of sandbox Pods; it needs no RBAC and its token is not mounted. |
| `FLOW_CODING_K8S_PRIORITY_CLASS` | empty | PriorityClass of sandbox Pods. |
| `FLOW_CODING_K8S_EXTRA_LABELS` | empty | `k=v` CSV added to sandbox objects. |
| `FLOW_CODING_K8S_EXTRA_ANNOTATIONS` | empty | `k=v` CSV added to sandbox objects. |
| `FLOW_CODING_K8S_NETWORK_POLICY` | `true` | Flow ensures the sandbox NetworkPolicies itself. The Helm chart sets `false` when it renders them. |
| `FLOW_CODING_K8S_FLOW_NAMESPACE` | `flow` | Namespace of the Flow Pods (NetworkPolicy peer). |
| `FLOW_CODING_K8S_FLOW_POD_SELECTOR` | `app.kubernetes.io/name=flow` | Labels of the Flow Pods (NetworkPolicy peer). |
| `FLOW_CODING_K8S_PROXY_NAMESPACE` | `flow-sandboxes` | Namespace of the egress proxy. |
| `FLOW_CODING_K8S_PROXY_POD_SELECTOR` | `app.kubernetes.io/name=flow-egress` | Labels of the egress proxy Pods. |
| `FLOW_CODING_K8S_QPS` / `FLOW_CODING_K8S_BURST` | `20` / `40` | client-go rate limits. |

Example:

```dotenv
FLOW_CODING_PROVIDER=kubernetes
FLOW_CODING_INSTANCE_ID=flow             # flow.dev/instance label; GC only touches this instance
FLOW_CODING_IMAGE=ghcr.io/leozhengliu-pixel/flow-sandbox@sha256:...
FLOW_CODING_IMAGE_PULL_SECRETS=registry   # CSV of Secret names
FLOW_CODING_SIZE_MEDIUM=cpu=2,memory=16Gi,ephemeral=40Gi,pids=8192
FLOW_CODING_K8S_NAMESPACE=flow-sandboxes
FLOW_CODING_K8S_RUNTIME_CLASS=gvisor      # empty = runc
FLOW_CODING_K8S_NODE_SELECTOR=flow.dev/pool=sandbox
FLOW_CODING_K8S_TOLERATIONS=flow.dev/sandbox=true:NoSchedule
FLOW_CODING_K8S_EXTRA_LABELS=team=platform
FLOW_CODING_REGIONS=eu,us                 # region pinning via required node affinity
```

The egress NetworkPolicy allows only DNS (kube-dns), the Flow Pods and the egress
proxy; there is no `ipBlock`, so `169.254.169.254` and every other address stay
unreachable. When `FLOW_CODING_RUNTIME_ADDR` is set, only that port of the Flow
Pods is allowed; otherwise any Flow Pod port is (NetworkPolicy ports are Pod
ports, which the Service URL does not reveal). The proxy port is the port of
`FLOW_CODING_EGRESS_PROXY_URL`, default 3128. Enforcement depends on the CNI.

Flow's Role in the sandbox namespace needs: pods (create, get, list, delete),
pods/log (get), pods/exec (create, get), secrets (create, get, list, delete, patch),
persistentvolumeclaims (create, get, list, delete), namespaces (get, the sandbox
namespace only), networkpolicies (get, create, patch) when Flow manages them, and volumesnapshots (create, get, list, delete)
for the volumesnapshot strategy. Startup preflight checks these with
`SelfSubjectAccessReview`, plus the RuntimeClass, StorageClass and VolumeSnapshot
CRD.

#### Docker provider

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_DOCKER_HOST` | `unix:///var/run/docker.sock` | Docker Engine endpoint. |
| `FLOW_CODING_DOCKER_NETWORK` | `flow-sandbox` | Internal network (no default route) shared by sandboxes, the egress proxy and Flow. |
| `FLOW_CODING_DOCKER_RUNTIME` | empty | Container runtime, e.g. `runsc`. |

#### OpenSandbox provider

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_OPENSANDBOX_URL` | `http://opensandbox-server.opensandbox-system.svc.cluster.local` | Lifecycle server base URL (`/v1` is appended unless present). The default is the `opensandbox-server` chart's Service in the same cluster. |
| `FLOW_CODING_OPENSANDBOX_API_KEY` | empty | Sent as `OPEN-SANDBOX-API-KEY` (secret; `_FILE` supported). Must match the server's `server.api_key`. |
| `FLOW_CODING_OPENSANDBOX_REQUEST_TIMEOUT` | `30s` | Timeout of every lifecycle and execd call except create. |
| `FLOW_CODING_OPENSANDBOX_CREATE_TIMEOUT` | `10m` | Timeout of `POST /sandboxes`, which the server answers once the Pod runs (image pull included). Creates run in the background. Keep it above the server's `sandbox_create_timeout_seconds`. |
| `FLOW_CODING_OPENSANDBOX_RETRIES` | `3` | Retries of idempotent calls on network errors, 409, 429 (honouring `Retry-After`) and 5xx (0-10). |
| `FLOW_CODING_OPENSANDBOX_CA_FILE` | empty | PEM CA bundle for an `https` URL. |
| `FLOW_CODING_OPENSANDBOX_INSECURE_SKIP_VERIFY` | `false` | Skip TLS verification (development only). |
| `FLOW_CODING_OPENSANDBOX_EXTRA_METADATA` | empty | `k=v` CSV added to every sandbox's metadata (Kubernetes label rules; `flow.dev/` and `opensandbox.io/` keys are reserved). |
| `FLOW_CODING_OPENSANDBOX_EXTENSIONS` | empty | `k=v` CSV passed through as the create request's `extensions`. |
| `FLOW_CODING_OPENSANDBOX_POOLS` | empty | OpenSandbox Pool per size, e.g. `small=flow-small` (`extensions.poolRef`; the Pool template must use the Flow sandbox image and provides image and resources). Cannot be combined with the egress policy. |
| `FLOW_CODING_OPENSANDBOX_SIZE_<SMALL\|MEDIUM\|LARGE>` | empty | `resourceLimits` of a size verbatim (e.g. `cpu=8,memory=64Gi,gpu=1`), instead of cpu and memory from `FLOW_CODING_SIZE_*`. |
| `FLOW_CODING_OPENSANDBOX_EPHEMERAL_STORAGE` | `false` | Also send the size's ephemeral storage as the `ephemeral-storage` limit. |
| `FLOW_CODING_OPENSANDBOX_EXPIRY_WINDOW` | `1h` | Sandboxes are created with this OpenSandbox timeout (at most Flow's deadline) and renewed at half of it while Flow observes them, so sandboxes of a Flow that is gone expire on their own (minimum `5m`). |
| `FLOW_CODING_OPENSANDBOX_EXECD_ACCESS` | `proxy` | `proxy` reaches execd through the server's `/sandboxes/{id}/proxy/44772` route; `endpoint` resolves `GET /sandboxes/{id}/endpoints/44772` and calls the Pod directly. |
| `FLOW_CODING_OPENSANDBOX_EXECD_TOKEN` | empty | `X-EXECD-ACCESS-TOKEN` for execd, when it requires one (secret). |
| `FLOW_CODING_OPENSANDBOX_RUN_AS_UID` | `1000` | uid and gid of the runner, exec and the debug terminal (`0` keeps execd's user). |
| `FLOW_CODING_OPENSANDBOX_TOKEN_PATH` | `/tmp/flow/token` | Where Flow writes the sandbox token (mode 0600) inside the sandbox; the runner's `FLOW_TOKEN_FILE`. Its directory also holds the runner's pid and exit code. |
| `FLOW_CODING_OPENSANDBOX_EGRESS_POLICY` | `off` | `proxy` sends a deny-by-default OpenSandbox `networkPolicy` allowing only the Flow runtime host, the egress proxy host and `FLOW_CODING_OPENSANDBOX_EGRESS_ALLOW`, so everything else must go through Flow's egress proxy. Needs OpenSandbox's egress sidecar (`[egress]`; `dns+nft` mode also blocks direct IPs). |
| `FLOW_CODING_OPENSANDBOX_EGRESS_ALLOW` | empty | Extra domains for the egress policy (domains only, no IPs). |
| `FLOW_CODING_OPENSANDBOX_IMAGE_USERNAME` / `FLOW_CODING_OPENSANDBOX_IMAGE_PASSWORD` | empty | Registry credentials for a private sandbox image (`image.auth`); the password is a secret. |

`FLOW_CODING_RUNTIME_URL` must be reachable from OpenSandbox's sandbox Pods; in
the same cluster use Flow's Service URL (the Helm chart's default). The
`FLOW_CODING_K8S_*` settings do not apply; RuntimeClass and user namespaces are
OpenSandbox server settings (`[secure_runtime]`, its pod template).

#### Local provider (development only)

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_LOCAL_COMMAND` | empty | Absolute path of the launcher that isolates and runs the sandbox runner. Required with `FLOW_CODING_PROVIDER=local`. |
| `FLOW_CODING_LOCAL_ROOT` | `$TMPDIR/flow-local-sandboxes` | Directory for per-sandbox directories (token, home, `runner.log`) and workspace volumes. |

#### Reconcile loops, warm pool and GC

The sandbox reconciler runs every `FLOW_CODING_RECONCILE_INTERVAL` (leased rows,
safe on any number of replicas), gives a sandbox `FLOW_CODING_START_TIMEOUT` and
`FLOW_CODING_START_RETRIES` to start, archives runner logs as
`coding-logs-<workspace hash>-<sandbox>.log` on stop, and meters runtime in
5-minute increments priced by `FLOW_CODING_RUNTIME_PRICES`. The warm pool keeps
`FLOW_CODING_WARM_POOL` unbound sandboxes and recycles them after
`FLOW_CODING_WARM_POOL_MAX_AGE`. Orphan GC runs every `FLOW_CODING_GC_INTERVAL`
and deletes this instance's objects that no live row owns once they are older
than `FLOW_CODING_ORPHAN_GRACE`, and sweeps expired sandbox tokens. The warm
pool and GC take the Redis leader lock when Redis is enabled.

### Sandbox runner environment

The sandbox image (`deploy/sandbox-image/`) runs `flow-runner` (`sandbox-runner/`). Flow's sandbox provider sets these
variables on the sandbox container; operators don't set them on the Flow server.

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_RUNTIME_URL` | required | Flow's runtime endpoint as the sandbox reaches it (`FLOW_CODING_RUNTIME_URL`) |
| `FLOW_TOKEN_FILE` | `/var/run/flow/token` | File holding the per-sandbox token (`fcs_…`, mounted 0440 for gid 1000), re-read on every call |
| `FLOW_SANDBOX_ID` | from bootstrap | Sandbox id, used in logs |
| `FLOW_RUNNER_MODE` | `session` | `session`, `snapshot`, `debug`, `warm` or `restore` (the container command argument wins) |
| `FLOW_SANDBOX` | `1` | Always set for setup scripts and the agent, so repository scripts can detect the sandbox |
| `FLOW_SNAPSHOT` | unset | `1` while a snapshot is being built (setup and prepare script only) |
| `FLOW_CODING_BRANCH_PREFIX` | `flow/` | Fallback push prefix when the bootstrap carries no `repo.branchPrefix` (the server setting is described under [Triggers](#triggers)) |
| `FLOW_PIDS_LIMIT` | unset | `ulimit -u` applied to the agent process tree (the sandbox size's PID limit) |
| `FLOW_SNAPSHOT_ID` | from bootstrap | Snapshot to unpack in `restore` mode |
| `FLOW_ARCHIVE_URL` | unset | Archive URL for `restore` mode (fetched with the sandbox token); without it the runner uses the snapshot archive route. `flow-runner restore` exits `86` when the archive can't be restored |
| `FLOW_SANDBOX_SIZE` | unset | Sandbox size (`small`, `medium`, `large`), logged at startup |
| `FLOW_RUNNER_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` for the runner's JSON log (the Pod log) |
| `FLOW_WORKSPACE_DIR`, `FLOW_REPO_DIR`, `FLOW_BIN_DIR` | `/workspace`, `/workspace/repo`, `/opt/flow/bin` | Path overrides, for tests |

The runner never receives model provider keys. It points Claude Code (`ANTHROPIC_BASE_URL` plus `ANTHROPIC_AUTH_TOKEN`),
Codex (`~/.codex/config.toml` provider `flow`, key in `FLOW_LLM_TOKEN`), OpenCode (`OPENCODE_CONFIG` with an
OpenAI-compatible provider) and Pi (`~/.pi/agent/models.json` provider `flow`, key in `FLOW_LLM_TOKEN`) at Flow's
LLM proxy, using the sandbox token. git, `gh` and `glab` get short-lived
credentials from Flow at runtime (`flow-git-credential`; `~/.flow/cli-env`, which sets `GH_TOKEN`/`GH_HOST` or
`GITLAB_TOKEN`/`GITLAB_HOST`/`GITLAB_API_PROTOCOL`/`GLAB_CONFIG_DIR`/`NO_PROMPT=1`), and signed commits go through
`flow-sign`, which calls Flow's `/sign`. The image pins the CLI versions as Dockerfile build arguments.

### Environments and snapshots

Coding-session environments (Settings › Coding sessions) are stored in the
`coding_environments` table; the legacy `codingAgentSettings.environments` list
is moved there once at startup. Environment secrets are encrypted with
`FLOW_CODING_SECRET_KEY` (see [Secrets and commit signing](#secrets-and-commit-signing)).
These variables control snapshot builds and the debug terminal:

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_SNAPSHOT_STRATEGY` | `archive` | `archive` (tar.zst in `FLOW_STORAGE_DRIVER`, works everywhere) or `volumesnapshot` (Kubernetes CSI VolumeSnapshots; kubernetes provider and PVC workspaces only). |
| `FLOW_CODING_VOLUME_SNAPSHOT_CLASS` | empty | VolumeSnapshotClass; empty uses the cluster default. |
| `FLOW_CODING_ARCHIVE_PREFIX` | `coding-snapshots` | Object key prefix of snapshot archives in `FLOW_STORAGE_DRIVER`. |
| `FLOW_CODING_ARCHIVE_MAX_BYTES` | `10737418240` | Largest accepted snapshot archive upload. |
| `FLOW_CODING_SNAPSHOT_TIMEOUT` | `30m` | A build that runs longer fails with `snapshotFailed`. |
| `FLOW_CODING_SNAPSHOT_RETRIES` | `1` | Extra attempts of a snapshot build or restore after a lost sandbox (a failing prepare script is not retried). |
| `FLOW_CODING_SNAPSHOT_TTL` | `168h` | Ready snapshots expire and their storage is deleted after this. |
| `FLOW_CODING_SNAPSHOT_RETAIN` | `2` | Ready snapshots kept per environment; older ones are deleted. |
| `FLOW_CODING_SNAPSHOT_REFRESH_INTERVAL` | `24h` | A snapshot older than this is rebuilt when the default branch has moved. |
| `FLOW_CODING_DEBUG_TERMINAL` | on | `off` disables the environment debug terminal. |
| `FLOW_CODING_DEBUG_TERMINAL_TTL` | `20m` | Lifetime of a debug-terminal sandbox (billed as sandbox runtime to the user). |

Saving an environment queues a snapshot build whenever the image, mise config,
prepare script, dependency mode, secret names or base branch change. Build logs
are kept in the database (8 MiB per snapshot) together with the last 20
snapshots of each environment.

Snapshot strategies:

- `archive` (default): tar.zst of `/workspace` and `/home/flow`, stored through
  `FLOW_STORAGE_DRIVER` under
  `<FLOW_CODING_ARCHIVE_PREFIX>-<workspace hash>-<snapshot>.tar.zst` (object keys are
  flat: the local driver and signed file URLs reject `/`), capped by
  `FLOW_CODING_ARCHIVE_MAX_BYTES`, and restored by the `restore` init container
  (inline in the docker container).
- `volumesnapshot`: CSI `VolumeSnapshot` (`snapshot.storage.k8s.io/v1`, through
  the dynamic client) of a build PVC, with `FLOW_CODING_VOLUME_SNAPSHOT_CLASS`;
  restores are PVCs with the snapshot as `dataSource`.

### Egress proxy

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_EGRESS_PROXY_URL` | empty | Proxy sandboxes must use, e.g. `http://flow-egress.flow-sandboxes.svc.cluster.local:3128`. Set as `HTTP(S)_PROXY` with the sandbox's credentials. Empty means sandboxes have no Internet access. |
| `FLOW_CODING_EGRESS_ALLOWLIST` | empty | Extra domains for every sandbox; `.example.com` also matches subdomains. |
| `FLOW_CODING_EGRESS_DEFAULT_ALLOWLIST` | on | `off` drops the built-in code host, registry and toolchain list. |
| `FLOW_CODING_EGRESS_NO_PROXY` | empty | Added to `NO_PROXY`; the Flow runtime host is always included. |
| `FLOW_CODING_EGRESS_ACL_SECRET` | empty | Shared secret of the Squid ACL helper. When set, `POST /internal/coding-runtime/egress-check` answers the proxy and per-environment network modes apply; when empty the route returns 404 and the proxy uses its static allowlist. |

The proxy container (`deploy/egress-proxy`) reads `FLOW_EGRESS_FLOW_URL` (Flow's
runtime URL), `FLOW_CODING_EGRESS_ACL_SECRET` or `_FILE`,
`FLOW_CODING_EGRESS_ALLOWLIST`, `FLOW_CODING_EGRESS_DEFAULT_ALLOWLIST`,
`FLOW_EGRESS_ALLOWLIST_FILE`, `FLOW_EGRESS_BLOCK_CIDRS`, `FLOW_EGRESS_PORT`,
`FLOW_EGRESS_HELPER_CHILDREN` and `FLOW_EGRESS_ACL_TIMEOUT` (default `5s`).

### LLM proxy and models

Sandboxes never receive model API keys. Claude Code, Codex and the open-source harness call Flow's LLM proxy (`/internal/llm-proxy/{anthropic,openai,opensource}/v1/...`) with their sandbox token, and Flow forwards each request with the real key (design §12 and §20).

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_LLM_ANTHROPIC_BASE_URL` / `FLOW_CODING_LLM_ANTHROPIC_API_KEY` | `https://api.anthropic.com` / empty | Anthropic Messages upstream for Claude Code. Without a key the route answers 503. |
| `FLOW_CODING_LLM_OPENAI_BASE_URL` / `FLOW_CODING_LLM_OPENAI_API_KEY` | `https://api.openai.com/v1` / empty | OpenAI Responses and Chat Completions upstream for Codex. The base includes `/v1`. |
| `FLOW_CODING_LLM_OPENAI_WIRE_API` | `responses` | What the OpenAI upstream speaks: `responses`, or `chat` for providers that only offer Chat Completions (DeepSeek, vLLM, …). With `chat`, the LLM proxy translates Codex's Responses requests to Chat Completions and the answers (streamed or not, tool calls, reasoning, usage) back. Hosted tools such as web search are not available then, and `previous_response_id` is refused. |
| `FLOW_CODING_LLM_OPENSOURCE_BASE_URL` / `FLOW_CODING_LLM_OPENSOURCE_API_KEY` | empty | OpenAI-compatible upstream for OpenCode and Pi (vLLM, Ollama, OpenRouter). The key is optional. |
| `FLOW_CODING_MODELS_CLAUDE_CODE` | `claude-sonnet-4-5,claude-opus-4-1` | Claude Code model catalog. |
| `FLOW_CODING_MODELS_CODEX` | `gpt-5-codex,gpt-5` | Codex model catalog. |
| `FLOW_CODING_MODELS_OPEN_SOURCE` | empty | Open-source model catalog. |
| `FLOW_CODING_MODELS_PI` | empty | Pi model catalog (Helm: `coding.llm.models.pi`). Pi uses the OpenAI-compatible upstream above. Like the open-source catalog it is empty by default, so a Pi session needs a model listed here (Auto has nothing to pick otherwise). |
| `FLOW_CODING_MODEL_INFO` | empty | JSON display metadata for the model pickers: `{"gpt-5-codex":{"label":"GPT-5 Codex","group":"frontier","description":"Strong reasoning for multi-file changes","tier":"standard"}}`. `group` is `frontier` or `other`; `tier` (`small`, `standard` or `large`) is the tier Auto routes a task to (unknown models are `standard`); any field left out falls back to Flow's built-in labels and descriptions for well-known models, the model id, and a positional group (the first three catalog entries are Frontier, the rest Other models). Pickers list Auto, then Frontier, then Other models. `contextWindow` is the model's context window for Codex and Pi sessions (see [Codex context window](#codex-context-window)). Startup fails with a `FLOW_CODING_MODEL_INFO` error naming the model when an entry is invalid. |
| `FLOW_CODING_MODEL_PRICES` | empty | JSON, USD per million tokens: `{"claude-sonnet-4-5":{"input":3,"output":15,"cacheRead":0.3,"cacheWrite":3.75}}`. Unpriced models are recorded at zero cost, with a warning log and the `flow_coding_llm_unpriced_total` metric. |
| `FLOW_CODING_LLM_TIMEOUT` | `10m` | Upper bound for each proxied request, including streaming. |

In each catalog the first entry is what `auto` resolves to; "Restart with default model" switches a session back to `auto`. An Auto session falls back once to the next entry when the upstream reports the model missing (404 or model-not-found) or overloaded (503/529).

How the proxy behaves:

- **Models.** Requests that name another model are rewritten to the session's model. Claude Code's background Haiku calls are rewritten to the cheapest priced Claude model in the catalog.
- **Metering.** Usage comes from the response, including streamed usage events: Anthropic `message_start`/`message_delta`, Responses `response.completed`, and the chat completions usage chunk (the proxy sets `stream_options.include_usage`). Each request writes one `coding_usage_records` row.
- **Spend limits.** Over the spend limit, the proxy answers `402 {"error":{"type":"quota_exceeded"}}` with `X-Flow-Error-Code: quotaExceeded`. Spend decisions are cached for 30 seconds.
- **Fixed limits.** These are not configurable:
  - request bodies: 32 MiB;
  - rate: 240 requests per minute per session, with a burst of 60;
  - concurrency: 16 in-flight requests per session.
- **Logs.** Logs carry ids, the model, the status, token counts and the cost. They never contain prompts, completions, tokens or keys.

### Codex context window

Codex knows the context window only of the models it ships metadata for. For any other model in `FLOW_CODING_MODELS_CODEX` (for example a GLM, DeepSeek or Qwen model behind an OpenAI-compatible gateway), declare it per model with `contextWindow` in `FLOW_CODING_MODEL_INFO` (Helm: `coding.llm.modelInfo`):

```sh
FLOW_CODING_MODELS_CODEX=glm-5,gpt-5-codex
FLOW_CODING_MODEL_INFO='{"glm-5":{"label":"GLM-5","contextWindow":200000}}'
```

- **What it does.** Flow sends the value to the session's sandbox (bootstrap `harness.contextWindow`), and the runner writes it as `model_context_window = 200000` into `~/.codex/config.toml`. Only Codex sessions on that model get it: other Codex models, Claude Code, OpenCode, the built-in agent and the standalone agent worker are unaffected.
- **Pi.** A model in `FLOW_CODING_MODELS_PI` with a `contextWindow` gets it the same way, written as the model's `contextWindow` in `~/.pi/agent/models.json`; Pi compacts the conversation from it. Without one, Pi assumes 128000 tokens.
- **Accepted values.** A JSON integer from 1024 to 10000000 (tokens). Strings (`"200000"`), decimals (`200000.5`, `2e5`), zero, negative numbers and anything above 10000000 (so anything beyond JavaScript's safe-integer range) are rejected at startup. The runner checks again and ignores, with a warning in its log, a value that is not such an integer.
- **Unset.** Leave `contextWindow` out or set it to `null`: no `model_context_window` line is written and Codex keeps its own default, exactly as before. There are no built-in values; Flow never guesses a window.
- **When it takes effect.** The API reads `FLOW_CODING_MODEL_INFO` when it starts, so restart (or roll out) the API after changing it. A sandbox fetches its bootstrap once when it starts (a new session, or a session woken or restored from a snapshot), and the runner rewrites `config.toml` from it before every turn, both the first `codex exec` and each `codex exec resume` follow-up. A sandbox that is already running keeps the value it started with until it next starts. Editing `config.toml` by hand inside the sandbox does not stick, because the next turn overwrites it.
- **Declare the real limit.** Set the window the model actually supports through your provider or gateway. It tells Codex how much history fits; it does not raise any upstream limit, and requests over the provider's hard limit still fail there.

Three different limits:

| Setting | Controls | Set by Flow |
|---|---|---|
| `model_context_window` (`contextWindow`) | Total tokens (input plus output) the model accepts; Codex uses it for its context-usage figure and to decide when to compact | Only when configured, as above |
| `model_auto_compact_token_limit` | The token count at which Codex compacts the conversation | Never. Codex applies its own default |
| `FLOW_AGENT_MAX_OUTPUT_TOKENS` | Output tokens per turn of Flow's built-in agent | Not used by coding sessions |

### Secrets and commit signing

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_SECRET_KEY` | `FLOW_CONNECTOR_SECRET_KEY` | Base64 32-byte AES-256-GCM key (`_FILE` works) for environment secrets, users' commit signing keys and token material. Required (directly or through the fallback) when coding sessions are enabled. |

Environment secrets cannot be read back or changed, only deleted and added
again. Rotating or losing the key makes stored environment secrets and signing
keys unreadable; they must be added or uploaded again.

**Commit signing.** A key uploaded under Settings › Account › Commit signing (SSH or unencrypted OpenPGP) is stored encrypted under `FLOW_CODING_SECRET_KEY`, and the private key never enters a sandbox. The runner's `flow-sign` shim calls `POST /internal/coding-runtime/sign`, and Flow answers with an SSHSIG (namespace `git`) or an armored OpenPGP detached signature. When the workspace requires signed commits and the user has no stored key, the session fails with `missingCommitSigningKey`. Keys uploaded before this release stored no private key: `GET /api/account/signing-key` returns `needsReupload: true` for them, and the user must upload the key again.

### MCP servers in coding sessions

Coding-session agents (Claude Code, Codex, OpenCode, Pi) can use the workspace's
approved MCP connectors, for example an intranet code-search server. The
sandbox never gets the connector's credential or a network route to it:
Flow's MCP gateway (`/internal/coding-runtime/mcp/{id}`) relays the calls,
the same way the LLM proxy relays model traffic and the git relay relays
pushes.

| Variable | Helm value | Meaning |
| --- | --- | --- |
| `FLOW_CODING_MCP_SERVERS` | `coding.mcpServers` | Comma-separated application policy ids exposed to coding sessions in every workspace where that policy exists, in addition to the ones a workspace admin enables. |

A connector reaches a session when it is an MCP connector that is
**approved**, **workspace-wide** (shared), allowed by the workspace's
connector settings (MCP connectors on, not blocked by sensitive data
protection), and either enabled for coding sessions by a workspace admin
(Settings › Security › *Enable for coding sessions*, the policy's
`codingSessions` field) or listed in `FLOW_CODING_MCP_SERVERS`.

The runner bootstrap lists the session's servers (`mcpServers`), and the
runner adds each one to the harness config as a streamable-HTTP MCP server at
the gateway, authenticated with the sandbox token. For every request the
gateway checks the sandbox token (refused once the session or its sandbox
ends) and the policy again (refused as soon as an admin revokes it), then
opens the upstream connection with the stored credential
(`FLOW_MCP_CREDENTIALS`, or the session creator's connector authorization)
through the [trusted-endpoint policy](#trusted-private-endpoints). Each
`tools/call` is written to the workspace audit log as
`coding_session.mcp_tool_call` (server, tool, outcome, session, sandbox and
user; not the arguments or results). The gateway is stateless and offers no
server-to-client stream; elicitation is not available in sandboxes.

For the intranet example above, enable `mcp-sourcebot-production` for coding
sessions in the workspace, or set `FLOW_CODING_MCP_SERVERS=mcp-sourcebot-production`
(`coding.mcpServers: [mcp-sourcebot-production]`). Sessions then see a
`sourcebot` MCP server.

### Code hosts

**GitHub.** Coding sessions on GitHub use the GitHub App; its settings
(`FLOW_GITHUB_APP_*`) and registration are documented under
[GitHub App](#github-app).

**GitLab.** Coding sessions use the workspace's existing GitLab connection (access token or
OAuth). When coding sessions are enabled, the same GitLab webhook (see
[GitHub/GitLab review webhooks](#githubgitlab-review-webhooks)) also turns
Merge Request, Note and Pipeline events on session merge requests into session
follow-ups; enable those three triggers on the GitLab webhook. Flow opens the
draft merge request itself, so the sandbox token never needs to create one.

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_GITLAB_CREDENTIAL_MODE` | `project-token` | How sandboxes authenticate to GitLab: `project-token`, `oauth` or `connection` |
| `FLOW_CODING_GITLAB_TOKEN_SCOPES` | `read_repository,write_repository,read_api` | Scopes of the project access tokens Flow mints. Add `api` to let the agent reply with `glab mr note` |

- `project-token` (recommended): for each session Flow creates a project access
  token named `flow-cs-<sessionId>` (Developer role, the scopes above, expiring
  after at least one full day) and revokes it when the session ends. The
  orphan sweep (every `FLOW_CODING_GC_INTERVAL`) revokes any `flow-cs-*` token
  whose session has ended and `flow-sb-*` tokens of snapshot builds after 2
  hours. The connection token needs the `api` scope and the **Maintainer** role
  (or higher) on each project. On GitLab.com, project access tokens need the
  **Premium or Ultimate** tier; self-managed GitLab offers them on every tier.
  Without these, sessions fail with `noCodeAccess` and explain what is missing.
  With more than one Flow replica, set `FLOW_CONNECTOR_SECRET_KEY` (and Redis):
  every replica then serves the session's current token from the encrypted
  store, minting is serialized across replicas, and a stop on any replica
  revokes it for all of them. Without the key the token is kept per process,
  which is only correct with a single replica (Flow logs a warning). When
  GitLab rejects a token, the sandbox's git reports it, Flow drops it once
  GitLab confirms it is no longer active, and git retries the operation once.
- `oauth`: sandboxes get the workspace's GitLab OAuth access token (about 2
  hours; Flow refreshes it with `FLOW_INTEGRATION_GITLAB_TOKEN_URL`). It is not
  limited to one project.
- `connection`: sandboxes get the connection token itself. It is long-lived and
  broad; Flow logs a warning at startup when this mode is on.

Inside the sandbox, `glab` is authenticated at runtime only, through
`GITLAB_TOKEN`, `GITLAB_HOST`, `GITLAB_API_PROTOCOL`, `GLAB_CONFIG_DIR` and
`NO_PROMPT` from the short-lived credential. For a self-managed host the runner
also writes `glab config set --global host <host>` (never the token). The agent
is told to use `glab mr view`, `glab mr diff`, `glab ci status`, `glab ci get`
and `glab ci trace` (and `glab mr note` when the scopes allow it), and never to
create, merge or approve merge requests.

### Triggers

Coding sessions start from a delegated issue, Flow Agent chat, an issue
comment, a Loop's "Start a coding session" action, a pull/merge request, or
"Fix this PR/MR" on the review page. These variables shape the triggers:

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_PR_MENTION` | `@flow` | Mention that turns a PR/MR comment into a follow-up. `@flow rebase`, `@flow fix lint`, `@flow add tests` and `@flow fix` pick the matching quick action; anything else is passed on as review feedback. A "changes requested" review on a Flow PR needs no mention |
| `FLOW_CODING_BRANCH_PREFIX` | `flow/` | Branches Flow owns and the agent may push (besides the PR head for PR follow-ups). A rebase (a force push) from a comment is allowed only on these; the review page asks for confirmation on other branches |

Issues from integrations (email intake, Slack, Intercom and other Asks, API
applications) and PR/MR comments by people who are not workspace members are
external. Unless their source is listed under Settings › Coding sessions ›
Trusted external sources (`slack`, `email`, `integration:<name>`,
`appUser:<id>`, or `github:<owner>` / `gitlab:<group>` for PR comments), the
session waits in `awaitingApproval` for up to `FLOW_CODING_APPROVAL_TIMEOUT`
(see [Phase timeouts and retries](#phase-timeouts-and-retries)) and the team's
members get an Inbox notification. Loops may start sessions only on the
repositories allowed by "Repository access for Loops", and their spend counts
against the Loop limit (and per-loop overrides) in Usage & limits.

### Browser testing and artifacts

Coding-session agents can start the app inside their sandbox, test it in headless Chromium, and attach before/after
screenshots and recordings to the session and to the draft PR/MR (`docs/coding-sessions-design.md` §17).

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_CODING_BROWSER` | on | `off` removes the browser tools from the sandbox, drops the browser guidance and refuses artifact uploads (403) |
| `FLOW_CODING_ARTIFACT_MAX_BYTES` | `10485760` | Maximum size of one screenshot or recording. Larger uploads get 413; the runner retries a too-large PNG as JPEG |

Fixed limits: PNG and JPEG screenshots and WebM or MP4 recordings only (the type is detected from the file contents,
not the declared type); at most 20 artifacts per turn and 200 per session.

Storage and links:

- Artifacts are stored through `FLOW_STORAGE_DRIVER` (local or S3) as `coding-artifact_<session>_<artifact>.<ext>`.
- The web app reads them through `GET /api/coding/sessions/{id}/artifacts/{artifactId}/content`, which follows the
  visibility of the session's agent thread. The artifact listing also returns signed URLs valid for one hour.
- PR/MR bodies get a "Screenshots" section between `<!-- flow:screenshots:start -->` and
  `<!-- flow:screenshots:end -->` with signed `/api/files/signed/` URLs valid for 30 days. The section is rewritten,
  with fresh URLs, after every upload while the PR/MR is open. Signed URLs use `FLOW_FILE_URL_SIGNING_KEY` (or the
  generated key) and the public base URL `FLOW_APP_URL`. Anyone holding a link can view the image until it expires.

Inside the sandbox (set as environment variables on the coding environment, never as secrets) the agent's
`browser_start_app` tool uses:

| Variable | Meaning |
|---|---|
| `FLOW_BROWSER_APP_COMMAND` | Command that starts the dev server (default: the `dev`, `start`, `preview` or `serve` script of `package.json`, run with the package manager found from the lockfile) |
| `FLOW_BROWSER_APP_URL` | URL the app serves (default: the URL the server prints, or `http://127.0.0.1:$PORT`) |
| `FLOW_BROWSER_APP_CWD` | Directory to run the command in, relative to the repository |

A repository can instead commit `.flow/browser.json` (`{"command", "url", "cwd", "port", "readyPattern", "env"}`).
The image installs a pinned Playwright and Chromium under `/opt/flow/playwright` and `/opt/ms-playwright`
(`deploy/sandbox-image/install-browser.sh`).

## Compose profiles

The default Compose configuration uses SQLite and local files. Optional service
profiles are available for local infrastructure testing:

```bash
# PostgreSQL
FLOW_DATABASE_DRIVER=postgres \
FLOW_DATABASE_URL='postgres://flow:flow@postgres:5432/flow?sslmode=disable' \
docker compose --profile postgres up -d

# MySQL
FLOW_DATABASE_DRIVER=mysql \
FLOW_DATABASE_URL='mysql://flow:flow@mysql:3306/flow' \
docker compose --profile mysql up -d

# MinIO-backed S3
FLOW_STORAGE_DRIVER=s3 FLOW_S3_BUCKET=flow-uploads FLOW_S3_REGION=us-east-1 \
FLOW_S3_ENDPOINT=http://minio:9000 FLOW_S3_ACCESS_KEY_ID=flow \
FLOW_S3_SECRET_ACCESS_KEY=flow-development-secret FLOW_S3_PATH_STYLE=true \
docker compose --profile s3 up -d

# Standalone Redis coordination with PostgreSQL
FLOW_DATABASE_DRIVER=postgres \
FLOW_DATABASE_URL='postgres://flow:flow@postgres:5432/flow?sslmode=disable' \
FLOW_REDIS_MODE=standalone FLOW_REDIS_ADDRS=redis:6379 \
docker compose --profile postgres --profile redis up -d

# Three-node development Redis Cluster with PostgreSQL
FLOW_DATABASE_DRIVER=postgres \
FLOW_DATABASE_URL='postgres://flow:flow@postgres:5432/flow?sslmode=disable' \
FLOW_REDIS_MODE=cluster \
FLOW_REDIS_ADDRS='redis-cluster-1:6379,redis-cluster-2:6379,redis-cluster-3:6379' \
docker compose --profile postgres --profile redis-cluster up -d
```

The Compose cluster is a development sharding fixture with three primary
nodes and no replicas. Production clusters should add replicas across failure
domains and use TLS plus ACL credentials.

The app service uses `restart: unless-stopped`, so it retries while a selected
database service completes its first-time initialization.

The `coding` profile adds the egress proxy for coding sessions with the docker
provider. The override file mounts the Docker socket into the app, which gives
it root-equivalent access to the host, so use it only on a development machine:

```bash
FLOW_CODING_SECRET_KEY=$(openssl rand -base64 32) \
FLOW_CODING_EGRESS_ACL_SECRET=$(openssl rand -hex 24) \
DOCKER_GID=$(stat -c %g /var/run/docker.sock) \
docker compose -f docker-compose.yml -f deploy/egress-proxy/compose.coding.yml --profile coding up --build
```

## Settings Execution

### Workspace policy execution

Workspace security preferences are enforced by the API, including session authentication methods, second-factor requirements, guest Agent access and file types. Passkeys can satisfy the second-factor challenge. A positive authenticator ceremony still needs verification on each deployment's origin/RP configuration.

New sign-ins start with 30 days or the longest session duration among the
account's active workspaces, whichever is longer. Each workspace enforces
its own shorter limit. When a provider sign-in creates a Flow account, the
first session starts with 30 days, before the first membership is granted. Existing sessions
keep their expiry. If membership checks are unavailable, retry sign-in.

If an identity provider changes during verification,
`POST /api/identity-providers/{id}/verify` returns 409. Review the new settings
and verify again. A 409 when revoking or resending an invitation or suspending
or resuming a member can mean the status changed. Refresh the list first.

Database migration 4 adds per-session authentication context for existing installations. New password sessions write this context atomically; external callbacks replace it with the verified provider context before issuing a cookie. Legacy sessions with an unknown authentication method must sign in again when method restrictions apply. MFA checks also apply before an interactive OAuth grant is issued for a workspace.

`reviewThirdPartyApplications` gates incoming OAuth applications. An authorization attempt creates an approval request without issuing a code. Administrators review it in Security settings. Approval binds the client ID and its scopes; requesting additional scopes requires another decision. Rejecting or removing approval blocks existing access tokens and refresh tokens while the policy is enabled. A delegated API key needs the `admin` scope to approve applications.

`GET/PUT /api/application-policies` and `DELETE /api/application-policies/{id}` manage application decisions and external Agent MCP connectors. A connector has a server URL, owner, personal/workspace scope and pending/approved/rejected status. Personal connectors are available only to their owner. When `allowedMcpConnectors` is `approved`, discovery and execution require approval; rejected connectors are always blocked. Turning MCP connectors off (`mcpConnectors: false`; they are on until an admin does, and HIPAA mode forces them off) also blocks tools from already-open Agent conversations.

When registering an MCP connector from an interactive session, you can include
`headers` in `PUT /api/application-policies`. Supply up to 16 authentication
headers as name and value pairs. A successful save with headers returns
`headersSaved: true`. After an interrupted registration, retry with the same
connector ID and settings. To change headers separately, use
`PUT /api/application-policies/{id}/headers`.

External MCP connectors support Streamable HTTP initialization, JSON/SSE responses, paginated `tools/list` and `tools/call`. They require both `FLOW_AGENT_TOOLS_ENABLED` and `FLOW_AGENT_WRITE_TOOLS`. In chat, comment threads and delegated issues, Flow Agent runs connector tools without asking, and records each call (connector, tool, arguments and a truncated result) in the conversation or the issue's agent activity. Tool annotations such as `destructiveHint` do not change this. It asks first only when the connector is set to always ask: `"toolApproval": "always"` on the connector (**Ask before running tools** in its settings row; workspace admins for workspace connectors, owners for personal ones). That is the only approval Flow Agent asks for: its own writes, deletes and status updates included, run at once. Loops run connector tools unattended. Discovery is bounded to 30 seconds, 10 pages per server and 128 tools total. Every call checks current membership and workspace policy again before it runs, so a connector removed, rejected or revoked since discovery is refused. Redirects and non-public production endpoints are rejected, unless the operator trusts the host (see [Trusted private endpoints](#trusted-private-endpoints)).

Whether a connector tool only reads data is the connector's own claim (MCP `readOnlyHint`; a tool without annotations may change data). A loop whose instructions forbid every change runs only the tools treated as read-only, and Flow Agent counts calls of the other tools as changes when it reports what it did. Workspace admins can override the claim per tool: `"toolAccess": {"<tool name>": "read" | "write"}` on the connector (**Tool access…** in its row in security settings). A tool not listed follows its annotation. Connecting records the tools the connector marks read-only (`readOnlyTools`, server-set). Only admins change `toolAccess`; an owner's save keeps it, and it is dropped when the owner points the connector at another URL.

For servers requiring bearer authentication, set `FLOW_MCP_CREDENTIALS` to a JSON object keyed by connector ID. Each value contains `url` and `token`. The URL must match the registered URL (ignoring a trailing slash). Alternatively, use the connector's advanced authentication headers or its Authorize action. Credentials are never returned by the policy API.

Remote OAuth discovers protected-resource and authorization-server metadata, binds PKCE S256 and resource audience, and supports client metadata documents, dynamic registration and pre-registered clients. `FLOW_MCP_OAUTH_CLIENTS` is a JSON object keyed by issuer URL, with `clientId` and optional `clientSecret` values for pre-registration. Callbacks are bound to the initiating browser session and current workspace policy. Refresh credentials are rotated under a connector-scoped lock, without blocking unrelated workspace mutations.

Set `FLOW_CONNECTOR_SECRET_KEY` to 32 random bytes encoded as base64 before using stored provider credentials or connector OAuth. Keep this key outside Git, stable across restarts, and identical across replicas. Database migration 5 stores authenticated encrypted credentials separately from workspace data, bootstrap, events and exports. To rotate the key, list the old one in `FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS` (see [Secrets at rest](#secrets-at-rest)); losing every key makes existing encrypted credentials unreadable.

The official Go MCP SDK handles protocol negotiation and bidirectional messages. Both form and URL elicitation render in full-page and toolbar Agent conversations. Form responses validate against the requested schema; declining or canceling sends no form content. Submitted field values are not copied into conversation history by Flow. URL confirmations open separately, and the user explicitly continues or declines. Legacy HTTP+SSE transport is not supported; use Streamable HTTP.

The support privacy control omits sender identity from **new** email intake records, their persisted events and email Ask requesters. It does not redact freeform message bodies or rewrite historical data. Sensitive data protection blocks Agent requests, external MCP tools and integration deliveries, and strips business content from outgoing notification emails. These technical controls are not a HIPAA certification or a substitute for deployment-specific compliance measures.

### Scheduled workflows

The workflow scheduler checks for due workflow runs every 15 seconds. With Redis enabled, one replica at a time runs the due workflows: it takes the `workflow-scheduler` leader lock and keeps it until just before its next check, so the other replicas skip their checks meanwhile. If that replica stops, its lock expires after `redis.lockTtl` and another replica runs the workflows that are still due. A run that started is not repeated, because each run checks it is still due when it takes the workspace write lock. Without Redis (a single replica), the replica runs every check itself.

Team stale-issue and closed-item archive sweeps run once per minute with up to 100 stale and 100 archive candidates per team. Production release completion rules run on the status transition, from either the API or a CI event, and do not repeat for a replayed completion. A pipeline-specific rule takes precedence over an all-production-pipelines rule. Invalid cross-team statuses or pipeline scopes are rejected when saving rules.

[Pulse summaries](pulse.md#summary-notifications) run at 06:00 in the member’s browser time zone, falling back to a team time zone and then UTC. Weekly summaries run on Mondays. Personal `daily`, `weekly` or `never` overrides the workspace schedule; `default` inherits it. Summaries count updates visible to the recipient and use the normal Inbox/email/desktop delivery preferences. A persisted per-recipient cursor prevents duplicates across scheduler restarts. New summary notifications are appended without rewriting existing notifications or issue records.

Asks email addresses must reference enabled, DNS-verified team intake addresses. Production verification reads the `_flow-intake` TXT record; sending the displayed verification string alone is insufficient. Forward received messages through the existing token-authenticated email intake endpoint. Matching addresses create a linked Ask and issue in the address's team. Message IDs deduplicate delivery retries. Flow does not run an SMTP receiving server; configure your mail service to forward inbound messages.

The integration directory offers GitHub, GitLab and Slack through deployment-configured applications and OAuth/webhooks. A configuration record alone does not mean authorization succeeded. Provider-owned marketplace agents and connectors without a Flow installation/authorization flow are not offered. Custom MCP servers remain available through the standard MCP connection flow.

## Repository Actions

GitHub and GitLab merge/close/reopen actions require an OAuth access token on
the configured connection or `FLOW_INTEGRATION_GITHUB_ACCESS_TOKEN` /
`FLOW_INTEGRATION_GITLAB_ACCESS_TOKEN` in the deployment. They return an error
when credentials are missing instead of changing only the local review state.
For self-hosted providers, set `FLOW_INTEGRATION_GITHUB_API_URL` (for example,
the enterprise `/api/v3` endpoint), `FLOW_INTEGRATION_GITLAB_API_URL`, or
`FLOW_INTEGRATION_GITLAB_HOST`. Workspace configuration cannot redirect these
deployment credentials to another API host. GitLab merge behavior remains
subject to the repository's merge policy, including asynchronous rebases.

## Row-Backed Issue Collections

Favorites, favorite folders, and resource subscriptions use metadata-only
transactions. Issue targets are authorized through indexed visibility checks.
Single-notification changes update the notification row directly. Browser
preference refreshes use `/api/resource-preferences`, preserving the loaded issue
and discussion caches instead of requesting another full bootstrap. Personal
favorite/subscription events are sent only to their owner; notification events
are restricted to the recipient.

Existing clients using `/api/issues` now send writes through the bounded issue
record implementation without changing their URLs. SSE connections and presence
heartbeats also use indexed entity visibility checks regardless of the web build
flag; they no longer retain a complete issue collection for each connection.
Legacy scalar patches keep their existing field-merge behavior, while document
snapshot versions remain checked.

The legacy `/api/bootstrap` response still includes complete collections. Issue
bodies and discussion records stream from SQL; a lightweight issue outline is
retained for visibility and reference projection. Each server admits one `GET /api/bootstrap` and one
`GET /api/exports/{id}/download` at a time, independently. A busy route
returns HTTP 503 with `Retry-After` immediately. The work deadline is
24 seconds for bootstrap and five minutes for exports. Each download
uses one consistent SQL read snapshot and releases it on completion or
cancellation. This reduces transient memory but does not turn the legacy client
into a paged client. Other compatibility workflows still require complete
collections.

With several API replicas, record-based issue, comment, agent, document,
project summary and user settings writes can commit without a workspace lock. The few writes that still
load and replace whole issue and content collections remember what they
loaded: records another replica created, changed or removed in the meantime
are kept as that replica left them, and when both changed the same record the
write runs again on fresh records (up to three times, then `409`). Audit
entries recorded after a change only append to the audit log.

For an app container limited to 1 GiB, `GOMEMLIMIT=650MiB` can leave headroom for
runtime overhead and filesystem cache. Compose passes this optional environment
variable through. It is a soft Go memory target, not a hard cap or an assurance
that arbitrary workspaces fit in 1 GiB; measure the actual workload and retain
the container memory limit.

The API stores issues in `issue_records`, with separate indexed label,
subscriber, permission, and activity references. Comments, activity events,
notifications, and notification deliveries use entity records instead of the
workspace JSON. Existing workspace collections migrate when the API opens the
database. [Stop older servers and workers](bounded-metadata-activation.md#what-to-stop)
and back up the database and files together before upgrading. Rollback
requires restoring the matching backup.

The bounded API is `/api/issue-records`, including `/groups`, `/bootstrap`,
`/{id}/context`, and the issue mutation subroutes. Cursors are tied to their
query and access scope. Clients must not reuse a cursor after changing filters.
Group counts describe the entire matching collection, independently of pages.
Project issue tabs and milestone filters use the same paged list/board. The
`/api/issue-records/project-summary?projectId=...` endpoint returns server-side
totals for milestones, assignees, labels, and project progress; these totals
must not be computed from the browser's retained pages.

Optional issue properties use sparse indexed rows, including milestone,
estimate, due date, completion dates, template, and external source. Existing
records are backfilled in checkpointed batches of 250 on upgrade. Allow this
migration to finish before sending traffic to the upgraded instance.

Web builds always use paged issue loading. Remove `VITE_PAGED_ISSUES` from
Vite and Compose environments and Docker build arguments. Helm deploys the
compiled web image.
The browser keeps up to 40 pages per issue list and targets 12 MiB per list.
A list can keep one oversized page. The shared cache holds up to eight lists
and 24 MiB in total. The browser reloads evicted pages using their cursors.
Request `projection=list` to omit description and document state; these results
have `isSummary: true` and must not replace full detail content.
Pages also have a 4 MiB payload budget, except
that one oversized record can be returned to ensure forward progress. Follow
`nextCursor` rather than assuming every page contains the requested row count.
Cursor checkpoints do not serialize workspace snapshots into localStorage.

Remove `VITE_SYNC_V2`, `VITE_APPLIED_REALTIME_CURSOR`,
`VITE_BOUNDED_BROWSER_CACHE`, `VITE_PROJECT_QUERY_WINDOWS`,
`VITE_INITIATIVE_QUERY_WINDOWS`, `VITE_PEOPLE_WINDOWS`, `VITE_PICKER_WINDOWS`,
`VITE_DOCUMENT_WINDOWS` and `VITE_TRASH_WINDOWS` from web build environments. The browser negotiates
server capabilities, resumes realtime from its last applied event, and keeps
navigation snapshots and issue details within their cache budgets.

Remove `FLOW_RECORD_ACCESS`, `FLOW_PRESENCE_MINIMAL`, `FLOW_DOCUMENT_RECORDS`,
`FLOW_TRASH_RECORDS` and `FLOW_DOCUMENT_RECORD_VERIFY` from API environments.
Keep the checkpoint acceptance setting in YAML or Helm as described in
[Document checkpoints](document-checkpoints.md).

The local issue store needs a browser session, a covered record journal and
current workspace authority.
A local issue workspace can seed and resume up to 512 visible issues. Larger
collections use the bounded browser cache and server paging.

Set `FLOW_LOCAL_STORE=off` on every API replica to opt out of the local store.
Open tabs learn about the change when they next check session or local-store
authority. Flow clears retained local-store databases at that origin and
reads from the API. The wipe also discards edits still waiting in the local
outbox. Reload after re-enabling to build a fresh store. See
[Local-first sync](architecture/local-first-sync.md).

Upgrading the web client removes the retired startup snapshot database and
its index. The operator opt-out uses network reads through the same web build.

Issue context accepts independent `commentsCursor` and `activitiesCursor`
parameters. Omit a cursor to start from the latest page; use the corresponding
cursor in the response for older history, or `-` to skip an exhausted stream.
Each stream returns at most 100 entries and approximately 1 MiB, with the same
single-record exception. MCP issue/document/milestone comment lists use opaque
SQL cursors and return at most 100 entries even if a higher limit is requested.

Search indexes are backfilled in checkpointed batches during startup. SQLite
uses FTS5 trigram indexing, MySQL uses its `ngram` full-text parser, and
PostgreSQL uses `pg_trgm`. For managed PostgreSQL, have a database administrator
install `pg_trgm` before upgrading if the app role cannot create extensions.
MySQL must provide the `ngram` parser. Search results use a bounded candidate
set; candidate-derived facets and semantic ranking are not exhaustive global
counts. Short terms can still require scans.

The general JSON request limit is 16 MiB. Some routes have lower limits.
Document creation and updates have a [separate limit](#document-request-size-limit).
Realtime replay limits each event to 256 KiB. Replay history uses up to
8 MiB per workspace and 16 MiB per process. Oversized events trigger
resynchronization. The transport budget defaults to 64 MiB per process.
Each collaboration socket has an 8 MiB outgoing queue budget and disconnects
slow consumers. The browser event backlog is bounded to 256 events and
approximately 4 MiB before requesting a resync.
Offline editor changes remain in the Yjs document; after 128 queued updates or
1 MiB, the provider derives a new delta after acknowledgements instead of
retaining another growing edit log. This does not impose a document-size cap
or provide durable offline storage; closing an unsaved editor can lose changes.

Imports reject more than 5,000 rows while parsing and run at most two background
jobs per API process. Agent output is bounded to 8 MiB and 1,024 parts; provider
history uses at most the latest 32 messages and approximately 8 MiB.

This is a staged migration, not a claim that every Flow module has completed
large-workspace support. Projects and several other modules still use complete
metadata collections; some advanced issue filters are not implemented in the
SQL compiler and return an explicit query error. Compatibility APIs can still
materialize complete collections. Keep the new UI mode limited to validated
workflows until those remaining paths migrate. Synchronous issue graph mutations
are bounded to 1,000 records; larger graph operations require batch processing.
