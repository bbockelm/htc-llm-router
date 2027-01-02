# Configuration

The router reads the HTCondor configuration with the subsystem `LLM_ROUTER`:
`CONDOR_CONFIG` or `/etc/condor/condor_config` and its `config.d`, or the root
file named by `-config`. Everything HTCondor configuration allows works: macros,
`include`, `if`, `@=` values, `LLM_ROUTER.<knob>` and `_CONDOR_<knob>`. With
`-local-name NAME`, `NAME.<knob>` and `LLM_ROUTER.NAME.<knob>` come first.

`htc-llm-router -check` validates the configuration, reads
`LLM_ROUTER_ADMIN_KEY_FILE`, and names knobs that start
with `LLM_ROUTER_`, `LLM_MODEL_` or `LLM_DEPLOYMENT_` but are not read, which is
usually a misspelling. It also warns of a model whose deployments are all
[restricted](#restricted-deployments), of `ALLOWED_USERS` with neither
`LLM_ROUTER_API_KEY_FILE` nor `LLM_ROUTER_REQUIRE_TOKEN`, and of a
`LLM_ROUTER_METRICS_LISTEN` that is not loopback only without
`LLM_ROUTER_ADMIN_KEY_FILE`.

Types:

| | |
|---|---|
| seconds | A number, an expression such as `15 * $(MINUTE)`, or a duration such as `90s` |
| number | A number or an expression |
| list | Words separated by commas or spaces |
| words | Split like the submit command `arguments`: whitespace separates, single quotes group, `''` inside quotes is one quote |
| weights | `name = number` pairs separated by commas; names may contain spaces |
| path | Absolute. `$(CONFIG_ROOT)` is the directory of the root configuration file |

## Router

| Knob | Default | |
|---|---|---|
| `LLM_ROUTER_INSTANCE` | `default` | Tags this router's jobs, so that two routers can share an access point |
| `LLM_ROUTER_STATE_DIR` | `$(LOCAL_DIR)/lib/htc-llm-router` | path. SQLite database and the key workers check |
| `LLM_ROUTER_POOL` | `htcondor` | `local` runs workers as processes on this machine, for development |
| `LLM_ROUTER_API_LISTEN` | `127.0.0.1:8080` | Client API |
| `LLM_ROUTER_API_URL` | `http://<host>:<port>/v1` from `API_LISTEN`, with `FULL_HOSTNAME` for a wildcard address | Where clients reach the API, for the collector ad |
| `LLM_ROUTER_METRICS_LISTEN` | `127.0.0.1:9090` | `/metrics`, `/status`, the [stats page](stats-page.md), the token and lease admin API under `/admin/`, and the [public status page](public-status.md). Keep it private, apart from `/public/`, or set `ADMIN_KEY_FILE`: the stats page names users |
| `LLM_ROUTER_ADMIN_KEY_FILE` | | path. Keys for the admin listener, one per line; blank lines and lines starting with `#` are skipped, and a key may not contain `:`. With it, every request to the admin listener except those under `/public/` needs `Authorization: Bearer <key>`, or HTTP Basic credentials with the key as the password and any user name, and is otherwise refused with 401. `/metrics`, `/status`, `/admin/`, `/ui/` and `/` all need a key. An empty or unreadable file stops the router at startup. The file is read once, at startup |
| `LLM_ROUTER_API_TLS_CERT`, `_API_TLS_KEY` | | path. Serve the client API over TLS |
| `LLM_ROUTER_API_KEY_FILE` | | path. Bearer keys the front end presents, one per line. A request with one is a gateway's, named `key-file`, and names its user in the user headers. With it, requests need a key or an [API token](../README.md#api-tokens) |
| `LLM_ROUTER_REQUIRE_TOKEN` | false | Refuse requests without an API token or a key from `API_KEY_FILE`. Without this or `API_KEY_FILE`, anyone who can connect can use any user name |
| `LLM_ROUTER_USER_HEADERS` | `X-HTC-User` | list. Headers naming the user, tried in order. A header naming two users is refused. A user token's request may only name the token's user |
| `LLM_ROUTER_DEFAULT_USER` | | User for requests without one, except those with a user token |
| `LLM_ROUTER_WARM_MAX` | 3600 | seconds. Longest [warm lease](../README.md#keeping-a-model-warm) |
| `LLM_ROUTER_WARM_MAX_LEASES` | 500 | Warm leases in force at once |
| `LLM_ROUTER_WARM_MAX_LEASES_PER_TOKEN` | 20 | Warm leases one token holds. A gateway token may warm for any user it names |
| `LLM_ROUTER_PRIORITY_HEADER` | `X-HTC-Priority` | Header with `interactive` or `batch`. Of several values, the least urgent wins |
| `LLM_ROUTER_DEFAULT_PRIORITY` | `interactive` | |
| `LLM_ROUTER_MAX_BODY_BYTES` | 67108864 | number |
| `LLM_ROUTER_KEEPALIVE` | 15 | seconds. Silence before a waiting stream gets SSE comments, and between comments on a [public event stream](public-status.md#waiting-for-a-model) |
| `LLM_ROUTER_MAX_ATTEMPTS` | 4 | Workers one request may be tried on |
| `LLM_ROUTER_USER_METRICS` | true | Publish series with a `user` label |
| `LLM_ROUTER_PUBLIC_WAITERS` | 1000 | number. [Public event streams and waits](public-status.md#waiting-for-a-model) open at once, for the whole router; more are refused with 503. 0 turns both endpoints off |
| `LLM_ROUTER_PUBLIC_WAIT_TIMEOUT` | 50 | seconds. Longest a public wait blocks. Keep it below the ingress's read timeout, 60 s for ingress-nginx |
| `LLM_ROUTER_PUBLIC_STREAM_MAX` | 1800 | seconds. A public event stream is closed after this; clients reconnect |

In `API_LISTEN`, `METRICS_LISTEN` and `WORKER_LISTEN`, an IPv4 address such as
`0.0.0.0:PORT` or `127.0.0.1:PORT` listens on IPv4 only, and `:PORT` on IPv4 and
IPv6.

## Under condor_master

```
DAEMON_LIST = $(DAEMON_LIST) LLM_ROUTER
DC_DAEMON_LIST = + LLM_ROUTER
LLM_ROUTER = /usr/sbin/htc-llm-router
```

The knobs HTCondor reads for every daemon apply, among them `LLM_ROUTER_LOG`
(default `$(LOG)/LlmRouterLog`), `LLM_ROUTER_DEBUG`, `LLM_ROUTER_ARGS`,
`LLM_ROUTER_NAME` (default `llm_router@$(FULL_HOSTNAME)`) and
`LLM_ROUTER_UPDATE_INTERVAL`. `condor_off -daemon LLM_ROUTER` stops the router.
Configuration changes need a restart: `condor_restart -daemon LLM_ROUTER`.

Whether run by `condor_master` or by hand, the router sends an ad with `MyType =
"LLMRouter"` to `COLLECTOR_HOST` every `LLM_ROUTER_UPDATE_INTERVAL` (default
`UPDATE_INTERVAL`, else 300 s), and withdraws it when it stops. Sending it needs
`DAEMON` authorization at the collector.

| Attribute | |
|---|---|
| `LLMRouterURL` | `LLM_ROUTER_API_URL` |
| `LLMRouterInstance` | `LLM_ROUTER_INSTANCE` |
| `LLMModels` | Model names |
| `LLMModelAds` | One ad per model: `Name`, `Aliases`, `APIs`, `ContextLength`, `State` (`ready`, `starting` or `cold`), `Workers`, `PendingWorkers`, `Slots`, `RunningRequests`, `QueuedRequests` |
| `LLMWorkers`, `LLMRunningRequests`, `LLMQueuedRequests` | Sums over the models |

```
condor_status -any -constraint 'MyType == "LLMRouter"' -af Name LLMRouterURL LLMModels
```

## Workers

| Knob | Default | |
|---|---|---|
| `LLM_ROUTER_WORKER_LISTEN` | | Port workers connect to |
| `LLM_ROUTER_WORKER_ADVERTISE` | | list. `host:port` workers dial to reach it. Workers send the host name as the TLS server name, so a TLS-passthrough proxy can route on it |
| `CCB_ADDRESS` | | list. Connection brokers to register with when workers cannot reach the router, as for any daemon. Port 9618 if none is given |
| `LLM_ROUTER_WORKER_CCB_TOKEN_FILE` | | path. IDTOKEN with READ authorization, given to workers for the broker |
| `LLM_ROUTER_WORKER_BINARIES` | | words. `platform=path` for each GOOS/GOARCH, e.g. `linux/arm64=/usr/libexec/htc-llm-router/htc-llm-worker-linux-arm64` |
| `LLM_ROUTER_WORKER_ORPHAN_TIMEOUT` | 600 | seconds. How long a worker lives without the router |
| `LLM_ROUTER_WORKER_GRACE` | 50 | seconds. How long an evicted worker lets requests finish, at most the job's vacate time less 15 s |
| `LLM_ROUTER_RELIABLE_ATTR` | `LLMReliable` | Machine attribute that marks a machine that stays |
| `LLM_ROUTER_SCHEDD_NAME` | | Schedd to submit to. Empty means the local one |
| `LLM_ROUTER_SCHEDD_ADDRESS` | | Sinful string of the schedd, skipping the collector |
| `COLLECTOR_HOST` | | Where a named schedd is looked up |

### Machines that take their slot back

The startd keeps the slot's ad in the job's directory as `.update.ad`, in the
`htcondor` directory beside the scratch directory when `STARTER_NESTED_SCRATCH`
is true (the default since HTCondor 25.4), and rewrites it about a second after
the slot's state or activity changes and every `UPDATE_INTERVAL` otherwise. A
worker reads it every 5 s. When it says `Activity == "Retiring"` or `Draining ==
True`, as after `condor_drain`, `condor_defrag`, `condor_vacate`, a `PREEMPT`
expression or preemption by another claim, the worker reports `draining`. The
router then sends it no more requests, stops counting it toward capacity and
submits a replacement if the model needs one. The worker lets running requests finish for up to 10
minutes, and no longer than the slot's `RetirementTimeRemaining` less the vacate
time and 15 s, then ends its job with exit code 0. The router removes the job
once it has no request running, if it is still there. Neither counts as a
failure of the machine or the deployment.

An evicted worker, one sent SIGTERM, reports `draining` and lets requests finish
for `LLM_ROUTER_WORKER_GRACE`, at most the vacate time less 15 s. HTCondor runs
its job again, and the router keeps counting it. The vacate time is the smaller
of the slot's `MachineMaxVacateTime` and the job's `JobMaxVacateTime`, of those
that are plain numbers in `$_CONDOR_MACHINE_AD` and `$_CONDOR_JOB_AD`.

## Fairshare and queues

| Knob | Default | |
|---|---|---|
| `LLM_ROUTER_FAIRSHARE_HALF_LIFE` | 3600 | seconds |
| `LLM_ROUTER_USER_WEIGHTS` | | weights. A user with weight 2 gets twice the share |
| `LLM_ROUTER_DEFAULT_USER_WEIGHT` | 1 | number |
| `LLM_ROUTER_INTERACTIVE_MAX_WAIT`, `_BATCH_MAX_WAIT` | 30, 1800 | seconds. Predicted wait above which a model that cannot grow refuses a user's request |
| `LLM_ROUTER_INTERACTIVE_MAX_QUEUED_PER_USER`, `_BATCH_...` | 64, 1000 | Waiting requests per user and model |
| `LLM_ROUTER_INTERACTIVE_TIMEOUT`, `_BATCH_TIMEOUT` | 600, 7200 | seconds. Longest wait before a request is refused |
| `LLM_ROUTER_INTERACTIVE_RESERVE` | 1 | Slots of each worker batch may not use |
| `LLM_ROUTER_MAX_PREEMPTIONS` | 3 | Times one batch request may be pushed off a worker |

## Scaling

| Knob | Default | |
|---|---|---|
| `LLM_ROUTER_SCALING_INTERVAL` | 10 | seconds |
| `LLM_ROUTER_TARGET_UTILIZATION` | 0.7 | number. Load interactive capacity is sized for |
| `LLM_ROUTER_INTERACTIVE_DRAIN`, `_BATCH_DRAIN` | 30, 900 | seconds. How soon a backlog should be gone |
| `LLM_ROUTER_IDLE_TIMEOUT` | 900 | seconds. How long surplus workers are kept |
| `LLM_ROUTER_STARVED_AFTER` | 600 | seconds. Idle time before the next deployment is tried |
| `LLM_ROUTER_STARTUP_TIMEOUT` | 3600 | seconds. Job start to engine ready, download included |
| `LLM_ROUTER_MAX_IDLE_JOBS` | 2 | Idle jobs per deployment |
| `LLM_ROUTER_PROFILE_MAX_AGE` | 30 days | seconds. Age at which a profile is benchmarked again |
| `LLM_ROUTER_HARDWARE_WEIGHTS` | | weights. What an hour of each GPU is worth, e.g. `NVIDIA GB10 = 1, Apple M4 Pro 64GB = 0.3` |

## Models

`LLM_ROUTER_MODELS` lists model tags: letters and digits. For each tag:

| Knob | Default | |
|---|---|---|
| `LLM_MODEL_<tag>_NAME` | the tag | The name clients ask for |
| `LLM_MODEL_<tag>_ALIASES` | | list |
| `LLM_MODEL_<tag>_DESCRIPTION` | | |
| `LLM_MODEL_<tag>_APIS` | `chat completions` | list of `chat`, `completions`, `responses`, `messages`, `embeddings` |
| `LLM_MODEL_<tag>_CONTEXT_LENGTH` | 8192 | Tokens per request |
| `LLM_MODEL_<tag>_MIN_WORKERS`, `_MAX_WORKERS` | 0, 1 | Workers in jobs; deployments at fixed addresses do not count, nor do [restricted](#restricted-deployments) deployments if the model has an open one |
| `LLM_MODEL_<tag>_REFERENCE_HARDWARE` | the first benchmarked | Hardware whose speed prices the model |
| `LLM_MODEL_<tag>_DEPLOYMENTS` | | list of deployment tags, most preferred first. New workers go to the first that can take one; surplus workers of the last go first |
| `LLM_MODEL_<tag>_FALLBACK` | | list of model tags from `LLM_ROUTER_MODELS`. Models that may answer an interactive request for this one; see below |
| `LLM_MODEL_<tag>_FALLBACK_AFTER` | 60 | seconds. How long an interactive request waits before it may fall back |
| `LLM_MODEL_<tag>_FALLBACK_WHEN_BUSY` | false | Fall back from a model whose workers are ready but busy, too |
| `LLM_MODEL_<tag>_AUTO` | | a model tag from `LLM_ROUTER_MODELS`. Offers `<name>-auto`, which this model answers if it is ready and the named model answers if not; see [Auto](#auto) |

### Fallback

An interactive request for a model with `FALLBACK` falls back once it has
waited `FALLBACK_AFTER` and the model has no ready worker. It goes to the first
model in the list with a free slot that supports the request's API and whose
context holds the prompt. If none has, it waits, and goes to whichever of the
model it asked for and its fallbacks can take it first. A ready model whose
workers are all busy is waited for, unless `FALLBACK_WHEN_BUSY` is true.

With `FALLBACK_WHEN_BUSY`, a fallback can be a second model for the same
server at a fixed address: the model's own slots are shared fairly between
users, and requests that have waited `FALLBACK_AFTER` go to the server's extra
slots in the fallback.

Only `/v1/chat/completions`, `/v1/messages` and `/v1/responses` requests fall
back; a `/v1/responses` request with `previous_response_id` or `conversation`
does not. Batch requests do not. A request falls back at most once, and not
after its first attempt has started; the fallback model's own `FALLBACK` does
not apply.

The model that answers is charged, and counts the request in its metrics. The
model asked for keeps starting, and its idle timeout counts from the last
request that fell back. A request that may fall back but finds no free slot,
while the model it asked for has no ready worker for it, counts toward the
workers of its first fallback, and toward the model it asked for only as a
request waiting for it, without its cost. `htc_llm_fallbacks_total{from, to}`
counts fallbacks.

With `FALLBACK_AFTER = 0`, a request falls back at once. If a fallback has or
can get a worker for it, a model with no ready worker for the request does not
throttle it, and a model that has no worker for it and cannot get one does not
refuse it with status 503.

### Auto

With `LLM_MODEL_<tag>_AUTO`, clients may also ask for `<name>-auto`, where
`<name>` is the model's `NAME`. An interactive request for `<name>-auto` goes to
the model if it has a ready worker the caller may use, and waits for a slot
there if its workers are busy. If the model has no ready worker the caller may
use, the request goes at once to the `AUTO` model, without `FALLBACK_AFTER`, and
counts toward starting the model as a fallback does. Once the model is ready,
requests for `<name>-auto` go to it.

The rules of [Fallback](#fallback) apply otherwise: only requests that may fall
back, and that the `AUTO` model can take and the caller may use, go to it; the
others wait for the model. A request for `<name>-auto` is handled as one for a
model with `FALLBACK_AFTER = 0`. The model's own `FALLBACK` knobs apply only to
requests for `<name>` and its aliases, and not to `<name>-auto`.

`/v1/models` lists `<name>-auto`, with `root` set to `<name>`, to the callers who
may use the model; other callers are refused with status 403. A request
answered by the `AUTO` model names that model in its response body and in
`X-HTC-Model`, and has `X-HTC-Fallback-From: <name>`. `<name>-auto` must not be
the name or alias of another model, and the `AUTO` model must support one of the
model's `APIS`.

In an API token's `models`, `<name>-auto` allows `<name>`, and allows the
`AUTO` model only to answer requests for `<name>-auto`. In `warm`, it stands for
`<name>`. Warming `<name>-auto` warms `<name>`.

## Deployments

A deployment is one way to run a model. Each knob is read as
`LLM_DEPLOYMENT_<model>_<deployment>_<knob>` and, if that is not set, as
`LLM_DEPLOYMENT_<deployment>_<knob>`, which every model listing that deployment
shares.

| Knob | Default | |
|---|---|---|
| `PLATFORM` | `linux/arm64` | GOOS/GOARCH of the machines; picks the worker binary |
| `MAX_WORKERS` | the model's | Workers of this deployment. A restricted deployment of a model with an open one is bounded only by this |
| `SLOTS` | 4 | Requests the engine runs at once |
| `MODEL_URL` | | Fetched by HTCondor file transfer for every job, e.g. `osdf:///...` |
| `MODEL_PATH` | last part of `MODEL_URL` | Where the weights are in the job's directory |
| `HARDWARE` | detected | Overrides the hardware name the worker reports |
| `REQUIREMENTS` | | Job requirements, one line |
| `SUBMIT` | | Submit commands, one per line, usually as `@=end ... @end`. The router writes `executable`, `arguments`, `requirements`, `queue` and the file-transfer commands itself |
| `ENGINE_COMMAND` | | words. Each word is a template: `{{.Model}}`, `{{.ModelPath}}`, `{{.Socket}}`, `{{.Slots}}`, `{{.ContextLength}}`, `{{.TotalContext}}` (context length × slots); see below |
| `ENGINE_ENV` | | words. `NAME=value` |
| `ENGINE_HEALTH` | `/health` | Path that answers 200 when the engine is ready |
| `ENGINE_CONTINUATION` | | `vllm` or `llama.cpp`: how a broken stream is continued. Empty: never |
| `ENGINE_CACHE_SALT` | false | Keep users from sharing KV-cache entries; vLLM only |
| `ENGINE_KV_CACHE_TOKENS` | context length × slots | Size of the prefix cache the router imitates |
| `EXPECT_PREFILL_TPS`, `EXPECT_DECODE_TPS` | 500, 50 | Speeds assumed until the first benchmark |
| `EXPECT_STARTUP` | 600 | seconds. Startup assumed until the first worker is ready |
| `MAX_RUNTIME` | 0 | seconds. How long the pool lets a job run. Ahead of it, by the startup time and 10 minutes, a worker stops counting toward capacity, so a replacement may start; 10 minutes ahead, it drains. 0 is no limit |
| `ALLOWED_USERS`, `ALLOWED_GATEWAYS` | | list. Restrict the deployment to these users and gateways; see below |

[examples/htc-llm-router.conf](../examples/htc-llm-router.conf) has two
deployments of one model, one of them shared.

### The engine's socket

The engine listens on the Unix socket `{{.Socket}}`, a path ending in `.sock` in
a new directory that only the job's user can enter. Other users of the machine
cannot connect to it, as they can to a loopback port. The worker also passes a
key in `VLLM_API_KEY` and `LLAMA_API_KEY`.

```
# vLLM
LLM_DEPLOYMENT_spark_ENGINE_COMMAND = vllm serve {{.ModelPath}} --served-model-name {{.Model}} \
    --uds {{.Socket}} --max-num-seqs {{.Slots}} --max-model-len {{.ContextLength}}
# llama.cpp: a --host ending in .sock is a socket
LLM_DEPLOYMENT_mac_ENGINE_COMMAND = llama-server -m {{.ModelPath}} --alias {{.Model}} \
    --host {{.Socket}} -np {{.Slots}} -c {{.TotalContext}}
```

`{{.Port}}` was removed in favor of `{{.Socket}}`: a command that uses it is
refused.

### Restricted deployments

A deployment with `ALLOWED_USERS` or `ALLOWED_GATEWAYS` serves only requests
from a user in `ALLOWED_USERS` or through a gateway in `ALLOWED_GATEWAYS`; with
neither, it serves everyone. Names are matched exactly, without wildcards. The
user is a user token's user, or the one `LLM_ROUTER_USER_HEADERS` names, or
`LLM_ROUTER_DEFAULT_USER`, which `-check` warns of if it is listed. It matches
`ALLOWED_USERS` only if an [API token](../README.md#api-tokens) or a key from
`LLM_ROUTER_API_KEY_FILE` vouches for it; a request with neither names its own
user and matches no one. The gateway is a gateway token's name, or `key-file`
for a key from `LLM_ROUTER_API_KEY_FILE`.

- The router starts a worker of a restricted deployment only for the load of the
  requests it allows. Other requests start workers of the model's open
  deployments, and never wait for, or go to, a restricted worker, even an idle
  one.
- Requests that a restricted deployment allows may use it and the open
  deployments: new workers go to the first deployment in `DEPLOYMENTS` that
  allows them and can take one. A deployment whose job has waited
  `LLM_ROUTER_STARVED_AFTER` gives way to the next deployment that allows the
  same requests.
- If the model has an open deployment with jobs, the model's `MIN_WORKERS` and
  `MAX_WORKERS` count only the workers of its open deployments: the minimum
  goes to them, and a restricted deployment is bounded only by its own
  `MAX_WORKERS`, so other callers cannot use up the model's maximum before the
  callers a restricted deployment allows get its workers. A model with only
  restricted deployments counts all of them.
- A request for a model whose every deployment is restricted to others falls
  back at once, without `FALLBACK_AFTER`, under the rules of
  [Fallback](#fallback), to a `FALLBACK` model the caller may use, and while it
  waits it counts toward starting the first of them. With no such fallback it is
  refused at once with status 403.
- A request falls back only to workers of the fallback model that it may use.
- A deployment at a fixed address may be restricted too.

A knob that is set must name someone: `ALLOWED_USERS = $(UNDEFINED)` is an
error, not an open deployment. To open a deployment, remove the knob.

`/v1/models` lists only the models the caller may use, and counts in their
availability only the workers it may use; `/v1/models/<id>` of another model is
404, and so is warming one. A [warm lease](../README.md#keeping-a-model-warm)
starts and keeps only workers its holder may use. The [public status page](public-status.md) counts the copies and hardware
of a model's open deployments, or of all its deployments if none is open. The
[stats page](stats-page.md) shows each deployment's allowed users and gateways;
`/v1/models` and the public page never do.

```
# The lab's own GPUs serve the lab; everyone else gets the shared pool.
LLM_MODEL_qwen_DEPLOYMENTS = lab shared
LLM_DEPLOYMENT_qwen_lab_ALLOWED_USERS = alice@example.edu, bob@example.edu
LLM_DEPLOYMENT_qwen_lab_REQUIREMENTS = Machine == "gpu1.example.edu"
```

### Fixed addresses

A deployment with `URL` is a server that is always running, such as a vLLM
service in a Kubernetes cluster. The router submits no jobs for it, never
scales it and never removes it. It is one worker with `SLOTS` slots, and may be
a model's only deployment, one of several, or a fallback.

| Knob | Default | |
|---|---|---|
| `URL` | | Base of the server's OpenAI-compatible API: a request to `/v1/chat/completions` goes to `<URL>/chat/completions` |
| `UPSTREAM_MODEL` | the model's `NAME` | The model name the server knows. Requests carry it in `model`; responses carry the model's `NAME` in its place |
| `API_KEY_FILE` | | path. Bearer key the server wants |
| `HARDWARE` | | Required. Hardware behind the server, for pricing and display |
| `SLOTS` | 4 | Requests sent to the server at once |
| `ENGINE_CONTINUATION`, `ENGINE_CACHE_SALT`, `ENGINE_KV_CACHE_TOKENS`, `EXPECT_PREFILL_TPS`, `EXPECT_DECODE_TPS`, `ALLOWED_USERS`, `ALLOWED_GATEWAYS` | | As above |

The router asks for `<URL>/models` every 15 s. When it answers with 2xx and
lists `UPSTREAM_MODEL`, the deployment is benchmarked as a new worker is and
goes into service. After two failed checks in a row it takes no new requests,
and requests for its model wait or fall back as for a model that is starting.
Three failed requests in a row take it out of service until its next check.

`PLATFORM`, `MAX_WORKERS`, `MODEL_URL`, `MODEL_PATH`, `REQUIREMENTS`,
`SUBMIT`, `ENGINE_COMMAND`, `ENGINE_ENV`, `ENGINE_HEALTH`, `EXPECT_STARTUP` and
`MAX_RUNTIME` are for jobs; setting one with `URL` is an error. With only
fixed addresses, the router needs neither `LLM_ROUTER_WORKER_LISTEN` nor
`CCB_ADDRESS`.

```
LLM_ROUTER_MODELS = $(LLM_ROUTER_MODELS) gptoss
LLM_MODEL_gptoss_NAME = gpt-oss-20b
LLM_MODEL_gptoss_APIS = chat, completions, responses
LLM_MODEL_gptoss_CONTEXT_LENGTH = 65536
LLM_MODEL_gptoss_DEPLOYMENTS = k8s
LLM_DEPLOYMENT_gptoss_k8s_URL = http://gpt-oss-20b.chtc.svc.cluster.local:80/v1
LLM_DEPLOYMENT_gptoss_k8s_UPSTREAM_MODEL = openai/gpt-oss-20b
LLM_DEPLOYMENT_gptoss_k8s_HARDWARE = NVIDIA A100 MIG 4g.20gb
LLM_DEPLOYMENT_gptoss_k8s_SLOTS = 8

# A cold model answers from it while it starts.
LLM_MODEL_qwen_FALLBACK = gptoss
```
