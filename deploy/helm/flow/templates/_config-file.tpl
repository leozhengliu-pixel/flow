{{- /*
config.file server: settings and the chart's own variables
(docs/configuration.md, "Helm").

The chart sets many FLOW_* variables itself (and the image presets a few with
ENV). Flow lets every variable win over the file, so a server: key for one of
them would never take effect. Instead, the chart writes the file's value into
its own variable:

  1. variables set by the user (config.env, coding.extraEnv, extraEnv,
     extraEnvFrom, secrets) win over everything, as before;
  2. then a config.file server: key or server.env entry;
  3. then the chart's value (config.appUrl, config.logLevel, database.*, ...);
  4. then Flow's built-in default.

A few variables follow from the Pod the chart builds (its port, paths,
volumes, database and storage drivers, Redis mode); the file may not set
those while the chart sets them, and rendering fails naming the chart value
to use instead.
*/ -}}

{{- /* Typed server: keys whose variable the chart may set: variable -> key under server. */ -}}
{{- define "flow.config.fileServerKeys" -}}
FLOW_APP_URL: appUrl
FLOW_LOG_LEVEL: log.level
FLOW_LOG_FORMAT: log.format
FLOW_ASSET_SHARED_KEEP_RELEASES: assets.sharedKeepReleases
FLOW_ASSET_FALLBACK_URL: assets.fallbackUrls
FLOW_DATABASE_PATH: database.path
FLOW_DATABASE_MAX_OPEN_CONNS: database.maxOpenConns
FLOW_DATABASE_MAX_IDLE_CONNS: database.maxIdleConns
FLOW_DATABASE_CONN_MAX_LIFETIME: database.connMaxLifetime
FLOW_REDIS_ADDRS: redis.addrs
FLOW_REDIS_TLS: redis.tls
FLOW_REDIS_PREFIX: redis.prefix
FLOW_S3_BUCKET: storage.s3.bucket
FLOW_S3_REGION: storage.s3.region
FLOW_S3_ENDPOINT: storage.s3.endpoint
FLOW_S3_PATH_STYLE: storage.s3.pathStyle
FLOW_S3_PREFIX: storage.s3.prefix
FLOW_TRUSTED_PRIVATE_ENDPOINTS: outbound.trustedPrivateEndpoints
FLOW_TRUSTED_PRIVATE_NETWORKS: outbound.trustedPrivateNetworks
FLOW_TRUST_PROXY_HEADERS: proxy.trustHeaders
FLOW_TRUSTED_PROXIES: proxy.trustedProxies
{{- end -}}

{{- /*
flow.config.file: the configuration file the chart mounts, as YAML: config.file
with the chart's values for file-only settings (settings without an
environment variable) added under server:. A key config.file sets itself
wins over the chart's value. Empty when there is no file to render.

  storage.uploadMaxBytes -> server.storage.uploadMaxBytes
  database.{recordJournalCapture,metadataSpoolBytes,authorizationStatementTimeoutMs} -> server.database
  documents.{requestBodyMaxBytes,checkpoints,teamRestrictions} -> server.documents
  telemetry -> server.telemetry, with Secret keys projected as header files
*/ -}}
{{- define "flow.config.file" -}}
{{- $file := deepCopy (default dict .Values.config.file) -}}
{{- with (default dict $file.server).listReads -}}
{{- if ge (int64 (default 1700000 .signal)) (int64 (default 4200000 .refusal)) -}}
{{- fail "server.listReads signal must be below refusal" -}}
{{- end -}}
{{- end -}}
{{- with .Values.storage.uploadMaxBytes -}}
{{- $server := default dict $file.server -}}
{{- $storage := default dict $server.storage -}}
{{- if not (hasKey $storage "uploadMaxBytes") -}}
{{- $_ := set $storage "uploadMaxBytes" (int64 .) -}}
{{- end -}}
{{- $_ := set $server "storage" $storage -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- with .Values.database.recordJournalCapture -}}
{{- $server := default dict $file.server -}}
{{- $database := default dict $server.database -}}
{{- if not (hasKey $database "recordJournalCapture") -}}
{{- $_ := set $database "recordJournalCapture" . -}}
{{- end -}}
{{- $_ := set $server "database" $database -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- with .Values.database.metadataSpoolBytes -}}
{{- $server := default dict $file.server -}}
{{- $database := default dict $server.database -}}
{{- if not (hasKey $database "metadataSpoolBytes") -}}
{{- $_ := set $database "metadataSpoolBytes" (int64 .) -}}
{{- end -}}
{{- $_ := set $server "database" $database -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- with .Values.database.authorizationStatementTimeoutMs -}}
{{- $server := default dict $file.server -}}
{{- $database := default dict $server.database -}}
{{- if not (hasKey $database "authorizationStatementTimeoutMs") -}}
{{- $_ := set $database "authorizationStatementTimeoutMs" (int64 .) -}}
{{- end -}}
{{- $_ := set $server "database" $database -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- with (default dict .Values.documents).requestBodyMaxBytes -}}
{{- $server := default dict $file.server -}}
{{- $documents := default dict $server.documents -}}
{{- if not (hasKey $documents "requestBodyMaxBytes") -}}
{{- $_ := set $documents "requestBodyMaxBytes" (int64 .) -}}
{{- end -}}
{{- $_ := set $server "documents" $documents -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- $checkpoints := (default dict .Values.documents).checkpoints -}}
{{- if ne $checkpoints nil -}}
{{- $server := default dict $file.server -}}
{{- $documents := default dict $server.documents -}}
{{- if not (hasKey $documents "checkpoints") -}}
{{- $_ := set $documents "checkpoints" $checkpoints -}}
{{- end -}}
{{- $_ := set $server "documents" $documents -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- if not .Values.config.fileConfigMap.name -}}
{{- $server := default dict $file.server -}}
{{- $documents := default dict $server.documents -}}
{{- if not (hasKey $documents "teamRestrictions") -}}
{{- $_ := set $documents "teamRestrictions" (ne (default dict .Values.documents).teamRestrictions false) -}}
{{- end -}}
{{- $_ := set $server "documents" $documents -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- $compactProgress := (default dict .Values.projects).compactProgressHistory -}}
{{- if ne $compactProgress nil -}}
{{- $server := default dict $file.server -}}
{{- $projects := default dict $server.projects -}}
{{- if not (hasKey $projects "compactProgressHistory") -}}
{{- $_ := set $projects "compactProgressHistory" $compactProgress -}}
{{- end -}}
{{- $_ := set $server "projects" $projects -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- if not .Values.config.fileConfigMap.name -}}
{{- with .Values.telemetry -}}
{{- $server := default dict $file.server -}}
{{- $telemetry := omit . "existingSecret" -}}
{{- with .existingSecret -}}
{{- if and .name .headers -}}
{{- $headers := deepCopy (default dict $telemetry.headers) -}}
{{- range $header, $key := .headers -}}
{{- $_ := set $headers $header (printf "/var/run/flow/telemetry/%s" $key) -}}
{{- end -}}
{{- $_ := set $telemetry "headers" $headers -}}
{{- end -}}
{{- end -}}
{{- $_ := set $server "telemetry" (mergeOverwrite $telemetry (default dict $server.telemetry)) -}}
{{- $_ := set $file "server" $server -}}
{{- end -}}
{{- end -}}
{{- if $file -}}
{{- toYaml $file -}}
{{- end -}}
{{- end -}}

{{- /* Variables that follow from the Pod: variable -> key under server and what to do instead. */ -}}
{{- define "flow.config.chartOwnedKeys" -}}
FLOW_HTTP_ADDR: {key: httpAddr, use: "the chart serves on port 8080; leave it out of the file"}
FLOW_STATIC_PATH: {key: staticPath, use: "the image serves the web app from /app/web; leave it out of the file"}
FLOW_ASSET_PREVIOUS_PATH: {key: assets.previousPath, use: "the image keeps the previous release in /app/web-previous; leave it out of the file"}
FLOW_ASSET_PEERS: {key: assets.peers, use: "set assets.peerFallback.enabled instead"}
FLOW_ASSET_SHARED_PATH: {key: assets.sharedPath, use: "set assets.shared instead"}
FLOW_DATABASE_DRIVER: {key: database.driver, use: "set database.driver instead"}
FLOW_REDIS_MODE: {key: redis.mode, use: "set redis.mode or redisBundled.enabled instead"}
FLOW_STORAGE_DRIVER: {key: storage.driver, use: "set storage.driver instead"}
FLOW_STORAGE_LOCAL_PATH: {key: storage.localPath, use: "uploads live on the chart's volume at /app/data/uploads; leave it out of the file"}
FLOW_TRUSTED_CA_FILE: {key: outbound.trustedCaFile, use: "set outbound.trustedCA instead"}
{{- end -}}

{{- /* flow.config.lookup (list map key...): the value at the keys as a JSON list of one, or "" when unset or null. */ -}}
{{- define "flow.config.lookup" -}}
{{- $node := first . -}}
{{- $found := true -}}
{{- range $key := rest . -}}
{{- if and $found (kindIs "map" $node) (hasKey $node $key) -}}
{{- $node = index $node $key -}}
{{- else -}}
{{- $found = false -}}
{{- end -}}
{{- end -}}
{{- if and $found (not (kindIs "invalid" $node)) -}}
{{- toJson (list $node) -}}
{{- end -}}
{{- end -}}

{{- /* flow.config.envValue: a file value as Flow turns it into its variable (lists joined with commas). */ -}}
{{- define "flow.config.envValue" -}}
{{- if kindIs "slice" . -}}
{{- $items := list -}}
{{- range . -}}
{{- $items = append $items (include "flow.config.envValue" .) -}}
{{- end -}}
{{- join "," $items -}}
{{- else if or (kindIs "float64" .) (kindIs "int64" .) (kindIs "int" .) -}}
{{- if eq (float64 .) (floor (float64 .)) -}}{{ int64 . }}{{- else -}}{{ . }}{{- end -}}
{{- else if kindIs "map" . -}}
{{- fail "config.file: a server setting the chart also sets must be a single value or a list" -}}
{{- else -}}
{{- toString . | trim -}}
{{- end -}}
{{- end -}}

{{- /*
flow.config.fileEnv (dict "root" . "env" <rendered flow.configmap.env>): the
chart variables config.file sets, as a JSON object variable -> value. Fails
for a chart-owned variable the file sets.
*/ -}}
{{- define "flow.config.fileEnv" -}}
{{- $root := .root -}}
{{- $server := $root.Values.config.file.server -}}
{{- if not (kindIs "map" $server) -}}{{- $server = dict -}}{{- end -}}
{{- $serverEnv := $server.env -}}
{{- if not (kindIs "map" $serverEnv) -}}{{- $serverEnv = dict -}}{{- end -}}
{{- $rendered := list -}}
{{- range regexFindAll "(?m)^  [A-Z][A-Z0-9_]*:" .env -1 -}}
{{- $rendered = append $rendered (trimSuffix ":" (trim .)) -}}
{{- end -}}
{{- $user := keys (default dict $root.Values.config.env) -}}
{{- if $root.Values.coding.enabled -}}
{{- $user = concat $user (keys (default dict $root.Values.coding.extraEnv)) -}}
{{- end -}}
{{- range $name, $owned := include "flow.config.chartOwnedKeys" $root | fromYaml -}}
{{- if has $name $rendered -}}
{{- if include "flow.config.lookup" (prepend (splitList "." $owned.key) $server) -}}
{{- fail (printf "config.file: server.%s sets %s, which the chart manages: %s" $owned.key $name $owned.use) -}}
{{- end -}}
{{- if hasKey $serverEnv $name -}}
{{- fail (printf "config.file: server.env.%s is managed by the chart: %s" $name $owned.use) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $result := dict -}}
{{- range $name, $key := include "flow.config.fileServerKeys" $root | fromYaml -}}
{{- $found := include "flow.config.lookup" (prepend (splitList "." $key) $server) -}}
{{- if and $found (not (has $name $user)) -}}
{{- $_ := set $result $name (include "flow.config.envValue" (first ($found | fromJsonArray))) -}}
{{- end -}}
{{- end -}}
{{- range $name, $value := $serverEnv -}}
{{- if and (not (kindIs "invalid" $value)) (not (has $name $user)) -}}
{{- $_ := set $result $name (include "flow.config.envValue" $value) -}}
{{- end -}}
{{- end -}}
{{- toJson $result -}}
{{- end -}}
