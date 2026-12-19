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
5. Scrape `LLM_ROUTER_METRICS_LISTEN` and load
   [deploy/prometheus/alerts.yml](deploy/prometheus/alerts.yml). It records
   `htc_llm:utilization:ratio_rate30m` (how busy each model is) and
   `htc_llm:user_fair_share:ratio6h` (what each user got over a fair share). The
   series are described in the [design](docs/design_notes/0001-router-design.md#10-how-busy-how-fair).

Set `LLM_ROUTER_API_KEY_FILE`. Without it, anyone who can connect can use any user name.

### Headers

| | |
|---|---|
| `X-HTC-User` (`LLM_ROUTER_USER_HEADERS`) | The user to account to. Required unless `LLM_ROUTER_DEFAULT_USER` is set. A header naming two users is refused. |
| `X-HTC-Priority` (`LLM_ROUTER_PRIORITY_HEADER`) | `interactive` or `batch`. Of several values, the least urgent. |

Behind LiteLLM, see [examples/litellm.yaml](examples/litellm.yaml).

The response has `X-HTC-Queue-Ms`, `X-HTC-Attempts`, `X-HTC-Request-Id` and,
once a worker has taken the request, `X-HTC-Model`, the model that answers. A
model may name others to answer interactive requests while it starts
(`LLM_MODEL_<tag>_FALLBACK`, see [configuration](docs/configuration.md#fallback)).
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
