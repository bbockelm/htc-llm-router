# Public status page

The admin listener (`LLM_ROUTER_METRICS_LISTEN`) serves a status page that needs
no sign-in at `/public/`, its scripts and styles under `/public/_next/static/`,
its data as JSON at `/public/api/status`, and ways to
[wait for a model](#waiting-for-a-model) under `/public/api/models/`. Nothing
else is served under `/public/`; the page is built on its own and holds nothing of
the stats page.

To publish it, have the ingress forward only the `/public/` prefix to the admin
listener, unchanged. Everything else on the admin listener stays private.
`/public/` needs no key from `LLM_ROUTER_ADMIN_KEY_FILE`.

## What it shows

Per model:

- name, description and context length, from the configuration;
- GPU type: the configured hardware of each deployment, or else the hardware
  its copies have reported;
- state: **ready** (a copy answers requests), **starting** (a copy is loading,
  with an estimate of the time left, or waiting for a GPU), or **asleep** (no
  copy; the first request starts one) with the usual startup time, or
  **unavailable** (every deployment is at a fixed address and none answers);
- whether it is [triggered](#triggered), and what its
  [fallbacks](#fallbacks) offer;
- copies ready and starting;
- requests running, and waiting by priority;
- over the last 24 hours and the last 7 days: requests, prompt tokens, output
  tokens, GPU-hours, median time to first token and median output tokens per
  second.

GPU types, copies, the state, whether the model is triggered and the usual
startup count only the model's open deployments, if it has any, and not its
[restricted ones](configuration.md#restricted-deployments). A fallback counts
as ready only with a copy on an open deployment. Requests and use count every
deployment.

It never shows users, counts of users, allowed users or gateways, machines, job or worker identifiers,
addresses, fair-share weights or error messages.

## Data

The status is built at most every 10 seconds; requests in between get the
same copy.

Startup estimates use the measured time from a job starting to its copy being
ready, kept per hardware, or `EXPECT_STARTUP` until a startup has been
measured. They do not include waiting for a GPU.

Requests, time to first token and output speed come from the samples behind the
stats page, kept in memory, so they count from the router's start. Tokens and
GPU-hours come from the usage history in the state database, kept for 8 days.
Each range in the JSON carries `measured_since` and `usage_since`: where those
two sets of figures begin.

GPU-hours are the GPU time charged to requests, in hours of the model's
reference hardware.

## Waiting for a model

Anyone may wait for a model to be ready, for example a job that runs before
one with an agent in it, so that the agent starts only once the model can
answer. Waiting does not start the model; send it a request first, take a
[warm lease](../README.md#keeping-a-model-warm), or have it started some other
way.

`NAME` below is a model's name or alias, as clients send it, slashes included.
Both endpoints report the model's state and nothing about its users, machines,
jobs or deployments.

### Events

`GET /public/api/models/NAME/events` is a stream of server-sent events. It
sends the model's state at once, then again whenever it changes, as an event
named `state`:

```
event: state
data: {"model":"big","state":"starting","triggered":true,"copies_ready":0,"copies_starting":1,"starts_in_seconds":540,"waiting_for_gpu":false,"fallback":null}
```

- `state`, `copies_ready`, `copies_starting`, `starts_in_seconds` and
  `waiting_for_gpu` are as on the page; `starts_in_seconds` is in whole
  seconds, and a model that is starting sends a new event as it counts down;
- `triggered`, see [Triggered](#triggered);
- `fallback`, see [Fallbacks](#fallbacks); `null` for a model with none.

Between events the stream sends a comment every `LLM_ROUTER_KEEPALIVE`
seconds. It ends after `LLM_ROUTER_PUBLIC_STREAM_MAX`; reconnect, as an
`EventSource` does by itself.

### Wait

`GET /public/api/models/NAME/wait` returns once the model is ready, or after a
timeout. Parameters:

| | |
|---|---|
| `timeout` | Seconds to wait, at most `LLM_ROUTER_PUBLIC_WAIT_TIMEOUT` (50 s), which is also the default. `0` answers at once |
| `if=triggered` | Return at once if the model is not ready and not triggered, and later if it stops being triggered without becoming ready. Without it the wait lasts until the model is ready or the timeout passes, whatever is happening |
| `accept=fallback` | A ready fallback is as good as the model. Without it only the model itself counts |

Each parameter may be given once.

The answer is the model's state, as in an event, with:

- `outcome`: `ready`, `fallback`, `not_triggered`, `trigger_ended` or
  `timeout`;
- `serving`: with `ready` the model's name, with `fallback` the fallback's.

| Status | Outcome | |
|---|---|---|
| 200 | `ready` | The model has a copy ready. With `accept=fallback` this wins over a ready fallback |
| 200 | `fallback` | With `accept=fallback`: the model has no copy ready, and `serving`, the first of its ready fallbacks, would answer an interactive request after `fallback.after_seconds` |
| 200 | `timeout` | The timeout passed first. Ask again |
| 409 | `not_triggered` | With `if=triggered`: the model is not ready, and nothing is bringing it up |
| 409 | `trigger_ended` | With `if=triggered`: the model stopped being triggered for 30 seconds without becoming ready |
| 404 | | No model by that name, or `LLM_ROUTER_PUBLIC_WAITERS` is 0 |
| 503 | | `LLM_ROUTER_PUBLIC_WAITERS` streams and waits are open. Try again after `Retry-After` |
| 400 | | A parameter is given twice, or has a value not listed above |
| 401 | | The API token or key is invalid, expired or revoked, as for the API (also 400, 403 or 503 when the API would answer so) |

A 200 means ready only with `outcome` `ready` or `fallback`; check it.

Start the model before waiting with `if=triggered`. A wait that begins first
finds it not triggered and answers `not_triggered`. A wait sees everything that
reached the router before it did.

`LLM_ROUTER_PUBLIC_WAITERS` is one limit for the whole router, with no share
per client: one client can hold every place. Rate-limit `/public/api/models/`
at the ingress. Setting it to 0 turns both endpoints off; they answer 404.

While anyone waits, the router looks for changes every 10 seconds, so an
event or a wait may come up to 10 seconds after the change.

### With an API token

A waiter may present an [API token](../README.md#api-tokens) or a key from
`LLM_ROUTER_API_KEY_FILE`, as `Authorization: Bearer` or `X-Api-Key`, exactly
as for the API; a gateway token names its user in `LLM_ROUTER_USER_HEADERS`.
Its copies, its triggers and its fallbacks then count, besides what the public
page counts, the restricted deployments the caller may use: with a token for
a user or gateway a lab deployment allows, a ready lab copy makes the model
ready, and demand that starts the lab triggers it. A token whose models or
access give it nothing more of a model sees what everyone sees.

A fallback counts only if the token may use it, as the API falls back only to
models the token allows.

A token that is invalid, expired or revoked is refused with 401, as by the
API; it is never taken for no token. Without a token or key the user headers
are ignored. Anything sent as a token or key is handled as the API handles it:
without `LLM_ROUTER_API_KEY_FILE` or `LLM_ROUTER_REQUIRE_TOKEN`, a placeholder
key that is not a token is anonymous, but the user headers are still checked,
and a malformed one gets 400; with either set, a dummy such as
`Bearer EMPTY` gets 401 where sending nothing gets the anonymous answer.
Answers to a caller that presents a token or key carry
`Cache-Control: private, no-store`, and every answer
`Vary: Authorization, X-Api-Key`. An event stream ends when its token expires, and a wait times out
then; a token revoked during a stream is not noticed until the client
reconnects. Waiters with tokens share `LLM_ROUTER_PUBLIC_WAITERS` with
everyone else. The answers still name no deployments, users or gateways. The
endpoints send no CORS headers, so a page on another site cannot send a token
to them.

### Triggered

A model is triggered when it has no copy ready and the router is bringing one
up, or would at its next scaling step:

- a job for it waits for a GPU or is starting;
- requests for it are waiting, or have arrived in the last few minutes, such
  that the router would start a copy for them;
- someone holds a [warm lease](../README.md#keeping-a-model-warm) on it;
- `LLM_MODEL_<tag>_MIN_WORKERS` is above zero;
- a request for it has been given to a fallback within
  `LLM_ROUTER_IDLE_TIMEOUT`.

Anyone's requests and leases count, but only for a copy the page would count:
on a model with an open deployment, demand that starts a restricted deployment
does not trigger it. A deployment held back after a failure still counts,
since the router tries again. A model whose deployments are all at fixed
addresses is never triggered.

The router's arrival rate decays over minutes, so a model stays triggered for a
while after its last request, as long as the router would still start a copy.
`trigger_ended` comes only after the model has been untriggered for 30
seconds, so that a job that leaves and is replaced does not end the wait. The
30 seconds belong to the model, not to one wait: a wait asked again after a
`timeout` within them carries on in them, and answers `trigger_ended` when
they end. A wait asked after them answers `not_triggered`.

### Fallbacks

`fallback` describes the models that may answer an interactive request for
this one (`LLM_MODEL_<tag>_FALLBACK`):

- `after_seconds`: how long a request waits before it may fall back
  (`FALLBACK_AFTER`);
- `when_busy`: `FALLBACK_WHEN_BUSY` is set;
- `ready`: the fallbacks with a copy ready on an open deployment, in order of
  preference;
- `active`: a request sent now would fall back: a fallback is ready, and the
  model has no copy ready or, with `when_busy`, no free slot.

Batch requests never fall back.

### From a script

This waits for `big` once it has been started, and fails if nothing is
bringing it up:

```sh
#!/bin/sh
# wait-for-model BASE MODEL: exit 0 once MODEL is ready, 1 if it is not
# being started, 2 if there is no such model.
base=$1 model=$2
while :; do
    out=$(curl -s -w '\n%{http_code}' --max-time 90 \
        "$base/public/api/models/$model/wait?if=triggered")
    case $out in
    *'"outcome":"timeout"'*) ;; # ask again
    *200) exit 0 ;;
    *409) exit 1 ;;
    *404) exit 2 ;;
    *) sleep 10 ;; # too many waiting, or a network error
    esac
done
```

Add `&accept=fallback` to the URL to accept a fallback, and drop `if=triggered`
to wait for the model however long it takes.

In a DAGMan workflow, run it as the PRE script of the node with the agent:

```
JOB agent agent.sub
SCRIPT PRE agent wait-for-model https://llm.example.org big
RETRY agent 2
```

A PRE script that fails fails the node; `RETRY` runs the script again. To wait
in a job instead, submit the script in the local universe as a parent of the
agent's node.
