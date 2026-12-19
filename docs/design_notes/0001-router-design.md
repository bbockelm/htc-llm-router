# htc-llm-router: design

Status: first implementation, for review. 2026-12-16.

Section 2 lists the decisions most worth arguing with. Section 12 lists what is
missing or unproven.

## 1. Shape

```
 clients ──► LiteLLM ──► htc-llm-router ──────── submits jobs ───────► schedd
             (authn,        │  ▲  ▲                                      │
              user and      │  │  └── worker connection, direct ──┐      │
              priority      │  │                                  │      ▼
              headers)      │  └───── or through a CCB ──────► htc-llm-worker  (one job)
                            │                                     │
                         SQLite                                inference engine, one model,
                                                               on 127.0.0.1
```

Two binaries:

- **htc-llm-router** queues and orders requests, places them on workers, submits
  and removes the jobs, and keeps the profiles.
- **htc-llm-worker** is the job's executable. It starts the engine, connects out
  to the router and proxies requests to the engine. It is static, so it runs
  inside any container image or directly on a Mac.

| Package | |
|---|---|
| `internal/api` | OpenAI and Anthropic endpoints; buffering, retry, resuming streams |
| `internal/sched` | Order of requests, placement, preemption, throttling |
| `internal/fairshare` | Usage per user |
| `internal/perf` | Profiles per (hardware, model, deployment); price of a request |
| `internal/fleet` | Worker jobs: submit, benchmark, put into service, scale, remove |
| `internal/tunnel` | Worker connections, direct and CCB |
| `internal/pool` | HTCondor through golang-htcondor; local processes for development |
| `internal/store` | SQLite |

## 2. Decisions to review

| # | Decision | Alternative | What would change my mind |
|---|---|---|---|
| 1 | Requests queue in the router, and an engine never gets more than its slots (§4) | Push to the engines and use their priorities | Measured GPU idle time between requests |
| 2 | A user is charged by tokens at the speed of one reference machine, not by wall-clock on the machine used (§5) | Charge real GPU time | Wanting users to feel the cost of slow machines |
| 3 | All GPU time is charged, also while nobody else waits; the half-life forgets it (§5) | Charge only time used while others wait | Users who run alone overnight being held back in the morning |
| 4 | Interactive requests cancel running batch requests, each at most 3 times (§4) | Only reserve slots | Too much batch work thrown away |
| 5 | A broken stream continues on another engine from its partial text (§7) | End every broken stream with an error | Visible seams in real models' output |
| 6 | Batch streams are held back until complete (§7) | Stream them like interactive ones | Batch clients that act on partial output |
| 7 | The profile key has a third part, the deployment (§6) | Exactly (hardware, model) | Only ever one engine per machine type |
| 8 | Workers authenticate to the router with a per-job secret and a pinned key, not with CEDAR or IDTOKENS (§8) | A CEDAR session end to end | Wanting HTCondor's authorization on this path |
| 9 | Configuration is HTCondor knobs, read as subsystem `LLM_ROUTER`; models and deployments are lists of tags with per-tag knobs ([configuration](../configuration.md)) | A YAML file of its own | Model descriptions outgrowing what knobs express comfortably |
| 10 | Throttling looks at what each user has queued, not at their past usage (§9) | Refuse the heaviest past users first | Light but bursty users being hit |
| 11 | Each model is scheduled on its own: priority, fairshare and preemption never cross models (§4, §5) | One fairshare pool over all models | Users who spread their work over several models to get more |
| 12 | Fairness is measured against an ideal division, separately from the usage that orders requests (§10) | Report usage only | The ideal being too far from what users expect |
| 13 | The router runs as a DaemonCore daemon under `condor_master` and sends one `LLMRouter` ad with a nested ad per model ([configuration](../configuration.md#under-condor_master)) | One collector ad per model | Wanting `condor_status` constraints on single models |

## 3. Life of a request

1. The front end's key is checked. The user comes from a header, as does the
   class: `interactive` or `batch`.
2. The prompt is hashed into a chain of 1 KiB blocks for KV-cache placement, and
   its tokens are estimated from a bytes-per-token ratio learned per model.
3. The scheduler admits it, refuses it with 429 and `Retry-After`, or queues it.
4. A worker is assigned, and the request goes down its connection.
5. The response comes back. If the worker goes away first, §7 applies.
6. The user is charged, and the observed speed is compared with the profile.

`/v1/chat/completions`, `/v1/completions`, `/v1/responses`, `/v1/messages` and
`/v1/embeddings` are passed to the engine's own implementation. The router does
not translate between APIs. Each model lists the ones its engines support.

`/v1/models` lists every configured model, running or not, with its state
(`ready`, `starting`, `cold`), workers, slots and queue length.

## 4. Order and placement

Each model has its own queue, workers and fairshare. Nothing on one model waits
for, or gives way to, a request for another: batch work on one model runs while an
interactive request for another waits for a machine.

The exception is fallback: an interactive chat request for a model with no ready
worker may, after `LLM_MODEL_<tag>_FALLBACK_AFTER`, go to the first model in
`LLM_MODEL_<tag>_FALLBACK` with a free slot. It takes only a free slot there, and
the model asked for goes on starting.

**Order.** All interactive requests go before all batch requests for the same
model. Within a class the user with the lowest usage goes first, counting what
their running requests are expected to cost. Within a user, first come first
served.

Strict priority means batch can starve for as long as interactive load fills the
workers. That is the stated requirement. `LLM_ROUTER_BATCH_TIMEOUT` (2 h) bounds the
wait.

**Batching.** Engines batch continuously up to `SLOTS` requests. The router sends
no more than that, so a waiting request stays reorderable. The cost is a gap of
one network round trip when a slot frees.

**Interactive headroom.** Batch may not use the last `LLM_ROUTER_INTERACTIVE_RESERVE` (1)
slots of a worker, except on a worker with a single slot. If interactive requests
still wait, the youngest batch request is cancelled and requeued at its original
place. After 3 times it is left alone. Nothing is cancelled once its output has
reached a client.

**Placement.** Among workers with a free slot, the lowest estimate wins:

```
(uncached prompt tokens / prefill speed + expected output / speed at concurrency n+1) / health
```

- *Uncached* comes from a per-worker LRU of prompt block hashes. This imitates the
  engine's prefix cache without asking it, so it can be wrong in both directions.
  Being wrong costs time and not correctness.
- *Health* is the worker's observed speed over its profile's (§6).
- Workers not marked reliable cost 25% more for interactive requests, and 50% more
  per earlier failure of the request.

A request does not wait for a busy worker that has its prefix cached when another
worker is free.

**KV cache between users.** Engines share cached prefixes between users, and
timing can reveal that somebody else sent the same prefix. `ENGINE_CACHE_SALT`
separates users on vLLM, at the price of not sharing common system prompts. It is
off by default.

## 5. Fairshare

Usage is kept per user *and model*: heavy use of one model gives no lower
priority on another. It is an exponentially decayed sum of normalized GPU-seconds
with a one-hour half-life. Divided by the time constant, it is the average number of GPUs the user
held, which is the number shown in `/status` and Prometheus. A user's weight
divides it.

**Price.** With continuous batching, a request's wall-clock time depends on its
neighbours, so it is priced from the profile:

```
price = weight × (uncached prompt / prefill speed + output / full-load output speed)
```

Both speeds are the *reference hardware's*: `LLM_MODEL_<tag>_REFERENCE_HARDWARE` if set, else the
machine type first benchmarked for the model. `LLM_ROUTER_HARDWARE_WEIGHTS` says what
that GPU is worth. As a result:

- A request costs the same on a Spark and on a Mac mini. The router chose the
  machine, not the user.
- A token of a large model costs more than one of a small model.
- KV-cache hits are nearly free to the user.
- Work lost to a vanished machine or to preemption is not charged again.

**Charging.** Every request is charged, whether or not another user was waiting.
Output is charged as it streams, prompt at the end, and the expected remainder is
reserved up front so that a burst of requests cannot get ahead of its own bill.

## 6. Profiles and abnormal workers

A worker is benchmarked through its connection before it gets traffic:

| | When | What |
|---|---|---|
| Full | No profile, a changed slot count, or a profile older than 30 days | Prefill with random text; output speed at 1, 2, 4 … `SLOTS` concurrent requests |
| Short | Otherwise | One prefill, one stream, compared with the profile |

Streamed requests then refine the profile with a weight of 5% each. A reading
more than 2× away counts as 2× away, so one sick machine cannot redefine normal.
Requests that are not streamed do not show prompt and output speed separately.
They count towards the worker's health only.

The same comparison gives each worker a health ratio, which:

- lowers its share of requests through the placement formula;
- is exported as `htc_llm_worker_speed_ratio`, with alert rules in
  `deploy/prometheus/alerts.yml`.

A request that fails on a worker goes back to it only after the worker answers
another request, or after 5 s. A worker that fails 3 requests in a row is
replaced. A machine where 2 workers fail within 2 hours is excluded by later
jobs' `requirements`. A deployment whose workers fail before they are in service
backs off from 30 s to 30 min; a failure after that counts against the machine
only.

SQLite holds the profiles, every benchmark made, usage, and the submitted workers
with hashes of their secrets.

## 7. Machines that disappear

Every machine is assumed to vanish unless its ad has `LLMReliable = True` (the
attribute name is configurable). The pool's administrator sets it in the machine's
HTCondor configuration. The router believes the ad, so whoever controls a desktop's
configuration can claim reliability too; a list of machines in the router's own
configuration would remove that. Detection:

| | Noticed after |
|---|---|
| Slot retiring (`condor_drain`, defrag, vacate): the slot's `.update.ad` says so, and the worker reports `draining`, is replaced, and ends its job | within about 6 s; running requests get up to 10 min, within the retirement time |
| Job evicted: the worker gets SIGTERM and reports `draining` | at once; running requests get up to `LLM_ROUTER_WORKER_GRACE`, within the vacate time |
| Connection closed | at once |
| Power or network lost | about 20 s (HTTP/2 ping, and a status line every 5 s) |

What happens to a request then:

| | |
|---|---|
| Not streamed | Nothing was sent, so it is run again |
| Streamed, batch | It was being held, so it is run again |
| Streamed, interactive, no output yet | Run again |
| Streamed, interactive, output sent | Continued if possible, else an error event |

**Continuing.** The partial answer is sent to another engine as an assistant
message to complete: `continue_final_message` on vLLM, the default assistant
prefill on llama.cpp. The client sees one stream with one id and combined usage.
Sampling from a prefix gives the same distribution as never having stopped, except
that the text may tokenize differently at the seam, and that another deployment of
the model may be quantized differently.

It is refused for tool calls, reasoning output, structured output, logprobs,
`n > 1`, and the Anthropic and Responses APIs. **Reasoning models are therefore
mostly not covered**: once thinking has been streamed, a lost worker is an error.

A request gets 4 attempts. A silent engine is given up on after 5 minutes, but
only for streams; a non-streamed request gives no sign of progress to judge by.

Streaming clients get SSE comments every 15 s while they wait. The first comment
commits the router to a 200, so a later failure arrives as an error event.

## 8. Connections

Workers always dial. Desktops accept no inbound connections, and the Spark release
blocks them in the firewall as well.

Over either path below the protocol is the same: TLS 1.3, one JSON message each
way, then HTTP/2 with the router as client.

- **Direct**: the router listens on `LLM_ROUTER_WORKER_LISTEN`.
- **CCB**: the router registers with one or more brokers as a daemon does, and
  workers ask the broker for it in streaming mode, since neither end can accept a
  connection. This needs a broker from HTCondor 25.12 or later, or htc-ccb. All
  traffic then passes through the broker, which sees only TLS.

**Trust.** The job's spooled `bootstrap.json` has the hash of the router's key and
a secret for this worker. The worker checks the key, the router checks the secret.
Neither is in the job ad, which others can read. On the CCB path the job also
carries an IDTOKEN for the broker if `LLM_ROUTER_WORKER_CCB_TOKEN_FILE` is set, which a pool that
requires authentication makes necessary. It needs READ only, and the owner of the
machine the job runs on can see it.

The machine's owner can also see prompts and answers. Nothing here prevents that.

**Workers that never arrive.** A worker gives up after `LLM_ROUTER_WORKER_ORPHAN_TIMEOUT`
(10 min) without a router. If it never reached one, its job stays in the queue until
the router has copied the end of its stderr to its own log.

**Restarts.** With a direct address, workers reconnect to a restarted router and
keep going. With CCB they cannot: the broker gives the new process a new id,
because cedar keeps the reconnect cookie in memory. Those jobs are removed and
resubmitted, which costs a cold start. Persisting the cookie in cedar would fix it.

## 9. Scaling and slowing down

Load and capacity are both in normalized GPUs. A worker's capacity is its profile's
speed relative to the reference, times its health.

```
needed = interactive arrival rate / 0.7
       + interactive backlog / 30 s
       + batch backlog / 15 min     (only if present workers need longer than a cold start)
```

Every 10 s, or at once for a model with no worker:

- **Grow** while capacity, including workers on their way, is below `needed` and
  `MAX_WORKERS` allows. Deployments are tried in the order configured. One whose
  job has been idle for 10 minutes is passed over for the next.
- **Shrink** by one worker when the load has fit without it for 15 minutes. It
  finishes its requests first. A job still waiting for a machine goes first,
  then a worker of the deployment configured last.

**Slowing down** starts when a model cannot grow: it is at `MAX_WORKERS`, or no
deployment can get a machine. A request is then refused if *its user's* predicted
wait is above `LLM_ROUTER_<class>_MAX_WAIT` (30 s interactive, 30 min batch). Under fairshare other
users go ahead of this one only up to the amount this user has queued, so

```
wait(u) = (queued(u) + Σ min(queued(v), queued(u) + this request) + running) / capacity
```

Someone with nothing queued is let in even when someone else has filled the queue.

## 10. How busy, how fair

Every series is per model. The ones naming a user can be turned off with
`LLM_ROUTER_USER_METRICS = false`.

**Busy.** `htc_llm_slot_seconds_total` integrates the slots of workers in service,
`htc_llm_busy_slot_seconds_total{class}` those running a request. Their rates give
utilization; a draining worker counts only its busy slots.
`htc_llm_queue_occupied_seconds_total{class}` is the time during which a request was
waiting, and `htc_llm_queued_users{class}` how many users have one waiting. Queue
wait per user is `htc_llm_user_queue_wait_seconds{class,user}`, a summary.

**Fair.** The fairshare ledger orders requests; it does not say whether the result
was fair. A separate meter does. Each second it takes the GPU time the model
delivered to a class and divides it, by weight, among the users of that class who
had unfinished requests. A user is never given more than their unfinished requests
still need; what that leaves goes to the others. Per user and class:

| Series | |
|---|---|
| `htc_llm_user_gpu_seconds_total` | What the user got |
| `htc_llm_user_fair_gpu_seconds_total` | What the division gave them |
| `htc_llm_user_owed_gpu_seconds` | How far behind the division their unfinished requests are; negative when ahead |

Over some hours the ratio of the first two is 1 for a user treated fairly. A user
who waits with nobody else around gets their fair share and no more, so idle time
does not count. Interactive requests going first does not count either: classes
are compared separately, and what priority costs batch shows in
`htc_llm_busy_slot_seconds_total{class}` and in batch queue waits.

The meter judges the result, not the ledger's choices, so it also catches unfair
outcomes the ledger did not intend: a decay that is too slow, preemption that hits
one user, or one user's requests landing on slow machines.

`deploy/prometheus/alerts.yml` records utilization and the 6-hour fair-share ratio,
and warns when a user gets less than half a fair share over 6 hours.

## 11. Model files

HTCondor's file transfer fetches `MODEL_URL` for every job, so a Pelican URL goes
through the plugin on the machine. Startup time is measured from job start and so
includes the download; it feeds the "longer than a cold start" test above.
Caching or PelicanFS would change only this section.

## 12. Open issues

**Tested**

- Two end-to-end suites with a fake engine: local processes, and one HTCondor pool
  on one Mac where workers arrive through the collector's CCB with an IDTOKEN. They
  cover every API, workers killed in mid-answer, preemption, a router restart, and a
  worker the broker refuses.
- llama.cpp (llama-server 1.2.0, Qwen2.5-0.5B on an M2 Pro) through the router:
  benchmark, buffered and streamed answers, and a stream whose worker is killed
  mid-answer goes on in a new worker with no gap or repeat. `TestLlamaCpp` runs
  it when `HTC_LLM_TEST_GGUF` names a model file. llama-server returns the
  prefilled text again in a buffered answer; only streams are continued, so this
  does not matter.
- llama.cpp in an HTCondor job (`TestHTCondorLlamaCpp`, stories260K, 1.2 MB): a
  request starts the job, file transfer brings the model, the worker dials the
  router by host name, and buffered and streamed answers come back. The
  benchmark halves its prompt when the engine rejects it, since a small
  vocabulary makes each word several tokens.
- `condor_master` runs the router as a DaemonCore daemon (`TestUnderMaster`): it
  reports ready, its `LLMRouter` ad reaches the collector, `condor_reconfig`
  leaves it running, and `condor_off` stops it and withdraws the ad. The master
  ran as an ordinary user.
- Configuration is read with golang-htcondor's parser: macros, `$(CONFIG_ROOT)`,
  `LLM_ROUTER.` scoping, `_CONDOR_` overrides, heredocs, misspelled knobs reported.
- Simulated time: per-model fairshare, the fairness meter for users with equal and
  unequal weights and with interactive load, and the utilization integrals.
- The alert and recording rules parse with Prometheus's own parser, and every
  series they use exists.
- By hand: two batch users with 40 and 12 clients on one worker ended with equal
  usage, and interactive requests did not queue. 19 batch requests were
  cancelled for two interactive clients in 40 s, out of about 110 started
  (decision 4).

**Unproven**

- vLLM and MLX have not been run. Continuation and `ignore_eos` on vLLM rest on
  its documentation.
- No GPU, no Linux execute machine and no Pelican transfer has been involved; tests
  use `file://`.
- LiteLLM has not been run against it. Its header forwarding was checked with
  v1.106.4 and an echo server: `add_user_information_to_llm_headers` only takes
  effect for models in `model_group_settings.forward_client_headers_to_llm_api`,
  which also pass on the client's own `x-*` headers. A client's
  `X-HTC-Priority` then arrives next to LiteLLM's.
- A `condor_master` started as root runs the router as the `condor` user, whose
  workers then belong to `condor`. Whether a schedd accepts those jobs has not
  been tried.
- The scaling constants are guesses.

**Missing**

- One router process, no failover. Queued requests are lost when it stops.
- The OpenAI Batch API (`/v1/batches`). `batch` is a priority, and the client has to
  hold its connection open.
- Engines that span machines.
