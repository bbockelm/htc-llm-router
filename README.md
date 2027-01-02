# htc-llm-router

Serves the OpenAI and Anthropic inference APIs from engines that run as
[HTCondor](https://htcondor.org) jobs, one model per job, on machines that may go
away at any time.

- Interactive requests go before batch ones. Within each class, GPU time is shared
  fairly between users.
- Workers are started and stopped with the load. When no more can be had, the
  users with the most queued are slowed down first.
- A request whose machine disappears is run again elsewhere. A stream that has
  begun is continued where possible.
- Each combination of hardware, model and deployment is benchmarked.

It expects something like [LiteLLM](https://docs.litellm.ai) in front of it to
authenticate users.

## Try it without HTCondor or a GPU

With Go and Node.js 24 (for the web pages; `make build workers` skips them):

```sh
make
PATH=$PWD/bin:$PATH bin/htc-llm-router -config examples/local.conf
```

```sh
curl -N localhost:8080/v1/chat/completions \
  -d '{"model": "fake", "stream": true, "messages": [{"role": "user", "content": "hello"}]}'
curl localhost:8080/v1/models
curl localhost:9090/status
```

The stats page is at <http://localhost:9090/>; see [docs/stats-page.md](docs/stats-page.md).

## Run it

1. `make`, and install `bin/htc-llm-router` and the `bin/htc-llm-worker-*` files.
2. Configure it in the HTCondor configuration, e.g. in
   `config.d/50-llm-router.conf`, starting from
   [examples/htc-llm-router.conf](examples/htc-llm-router.conf). The knobs are in
   [docs/configuration.md](docs/configuration.md). Check with
   `htc-llm-router -check`.
3. Have the access point's `condor_master` run it:
   ```
   DAEMON_LIST = $(DAEMON_LIST) LLM_ROUTER
   DC_DAEMON_LIST = + LLM_ROUTER
   LLM_ROUTER = /usr/sbin/htc-llm-router
   ```
   It logs to `$(LOG)/LlmRouterLog` and advertises itself to the collector:
   `condor_status -any -constraint 'MyType == "LLMRouter"' -af Name LLMRouterURL LLMModels`.
   It authenticates with HTCondor's own configuration and credentials, and
   submits its workers as the user it runs as. It can also be run by hand, as a
   user who can `condor_submit`.
4. Point LiteLLM at it: [examples/litellm.yaml](examples/litellm.yaml).
5. Scrape `LLM_ROUTER_METRICS_LISTEN`, with a bearer key from
   `LLM_ROUTER_ADMIN_KEY_FILE` if that is set, and load
   [deploy/prometheus/alerts.yml](deploy/prometheus/alerts.yml). It records
   `htc_llm:utilization:ratio_rate30m` (how busy each model is) and
   `htc_llm:user_fair_share:ratio6h` (what each user got over a fair share). The
   series are described in the [design](docs/design_notes/0001-router-design.md#10-how-busy-how-fair).

Create [API tokens](#api-tokens) and set `LLM_ROUTER_REQUIRE_TOKEN = true`, or
set `LLM_ROUTER_API_KEY_FILE`. Without either, anyone who can connect can use
any user name.

### API tokens

An administrator creates tokens on the admin listener
(`LLM_ROUTER_METRICS_LISTEN`), from the Access tab of the
[stats page](docs/stats-page.md) or with its API. The router keeps only a hash;
the secret, which starts with `htcllm_`, is shown once. A token is either

- a **user token**, bound to one user. Its requests are that user's. A user
  header naming anyone else is refused with 403; `LLM_ROUTER_DEFAULT_USER` does
  not apply.
- a **gateway token**, for a front end such as LiteLLM, with a name such as
  `litellm-chtc`. Its requests name their user in `LLM_ROUTER_USER_HEADERS`, and
  the gateway's name goes with each request to the scheduler and the log. It is
  the name a deployment's `ALLOWED_GATEWAYS` matches.

A token may be limited to some models (`models`, default `*`; an empty list is
refused) and allowed to warm some of those (`warm`, default none). It may expire,
and can be revoked at once. A revoked, expired or unknown `htcllm_` token gets
401; a model outside its scope gets 403.

Keys in `LLM_ROUTER_API_KEY_FILE` still work, as a gateway named `key-file` that
may use every model and warm none. With no key file and without
`LLM_ROUTER_REQUIRE_TOKEN`, requests without a token are let in as before, and a
key that is neither a token nor in the key file, such as a front end's
placeholder, is ignored.

The admin API, on the admin listener:

| | |
|---|---|
| `GET /admin/tokens` | Every token, without secrets, with its `state`: `active`, `expired` or `revoked` |
| `POST /admin/tokens` | Create one from a JSON object: `kind` (`user` or `gateway`), `user` or `gateway`, and optionally `models`, `warm`, `note`, and `expires_in` (seconds) or `expires_at` (RFC 3339). Answers 201 with `secret` and `token` |
| `DELETE /admin/tokens/{id}` | Revoke a token |
| `GET /admin/leases` | The warm leases in force |

The router does not authenticate these endpoints: whoever reaches the admin
listener can create tokens. Keep the listener private, and route `/admin/`
through an authenticating proxy that admits only token administrators,
separately from `/ui/` if the stats page has a wider audience. Behind
oauth2-proxy, the `X-Forwarded-User` or else `X-Forwarded-Email` header is recorded as
who created or revoked a token. Requests from another site's pages are refused.

```sh
curl -s -X POST -H 'Content-Type: application/json' http://127.0.0.1:9090/admin/tokens \
  -d '{"kind": "gateway", "gateway": "litellm", "warm": ["*"]}'
```

### Keeping a model warm

A job that will want a large model can ask for it to be started first, and
kept, with a token allowed to warm it:

```sh
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  https://router.example.org/v1/models/qwen3-30b/warm -d '{"seconds": 1800}'
```

While the lease lasts, the router plans for the model as if a request were
waiting: at least one worker starts, or stays, chosen as for a request. The
answer has the lease's end (`expires_at`), the `seconds` left, and the model's
`availability`, as in `GET /v1/models/{id}`; its `state` is `starting` when
the lease is about to start a worker. Calling again renews the lease;
`{"seconds": 0}` ends it. Without `seconds`, and above `LLM_ROUTER_WARM_MAX`,
the lease is `LLM_ROUTER_WARM_MAX` long. There is one lease per model, user and
gateway; a gateway token warms for the user its headers name. A lease ends no
later than its token, and revoking the token ends it at once. Past
`LLM_ROUTER_WARM_MAX_LEASES_PER_TOKEN` leases for one token, or
`LLM_ROUTER_WARM_MAX_LEASES` in all, a new lease gets 429. A lease costs the
user no fair share; requests do, as always. A restart forgets leases.

### Headers

| | |
|---|---|
| `Authorization: Bearer` or `X-Api-Key` | An [API token](#api-tokens) or a key from `LLM_ROUTER_API_KEY_FILE`. |
| `X-HTC-User` (`LLM_ROUTER_USER_HEADERS`) | The user to account to. Required unless `LLM_ROUTER_DEFAULT_USER` is set or the token is a user token. A header naming two users is refused. |
| `X-HTC-Priority` (`LLM_ROUTER_PRIORITY_HEADER`) | `interactive` or `batch`. Of several values, the least urgent. |

Behind LiteLLM, see [examples/litellm.yaml](examples/litellm.yaml).

The response has `X-HTC-Queue-Ms`, `X-HTC-Attempts`, `X-HTC-Request-Id` and,
once a worker has taken the request, `X-HTC-Model`, the model that answers. A
model may name others to answer interactive requests while it starts
(`LLM_MODEL_<tag>_FALLBACK`, see [configuration](docs/configuration.md#fallback)),
or offer `<name>-auto`, which another model answers at once while the model is
not ready (`LLM_MODEL_<tag>_AUTO`, see [configuration](docs/configuration.md#auto)).
A request answered that way has `X-HTC-Fallback-From`, the model asked for, and
the response body names the model that answered. A stream whose keepalives
began before the fallback has neither header.

### When the router cannot accept connections

Workers connect to `LLM_ROUTER_WORKER_ADVERTISE`. If nothing can reach the
router, set `LLM_ROUTER.CCB_ADDRESS = $(COLLECTOR_HOST)` instead, or name another
broker. It must support streaming:
HTCondor 25.12 or later, or
[htc-ccb](https://github.com/bbockelm/golang-ccb). The router needs `DAEMON`
authorization there, and workers need `READ`. In a pool that requires
authentication, give workers a token with
`condor_token_create -identity llm-worker@TRUST_DOMAIN -authz READ` and
`LLM_ROUTER_WORKER_CCB_TOKEN_FILE`.

### Machines that stay

The pool's administrator puts this in the configuration of an execute machine
that will not disappear:

```
LLMReliable = True
STARTD_ATTRS = $(STARTD_ATTRS) LLMReliable
```

## Tests

```sh
make test
```

`make test` downloads stories260K, a 1.2 MB llama model, into `testdata/`.

- `TestHTCondor` and `TestHTCondorLlamaCpp` start an HTCondor pool and need
  `condor_master` on `PATH`; `make test-short` skips them.
- `TestHTCondorLlamaCpp` also needs `llama-server` on `PATH`. A request starts a
  job, the job fetches the model by file transfer, and llama.cpp answers.
- `TestLlamaCpp` checks that a stream survives a lost worker with real text. It
  runs when `HTC_LLM_TEST_GGUF` names an instruct model, such as
  [Qwen2.5-0.5B-Instruct Q4_K_M](https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct-GGUF).

## More

[Design](docs/design_notes/0001-router-design.md)
