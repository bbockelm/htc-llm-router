# Stats page

The admin listener (`LLM_ROUTER_METRICS_LISTEN`, default `127.0.0.1:9090`)
serves a page with the router's performance and usage at `/ui/`; `/` redirects
there. The page names users by the identity the front end sends, usually an
email address. A page with no user data, for anyone, is at `/public/`; see
[public-status.md](public-status.md).

Without `LLM_ROUTER_ADMIN_KEY_FILE`, the page has no login, and whoever reaches
it can create API tokens: keep the admin listener private and reach it through
a tunnel.

With `LLM_ROUTER_ADMIN_KEY_FILE`, every request to the admin listener except
those under `/public/` needs a key from that file, as `Authorization: Bearer
<key>` or as the password of HTTP Basic credentials with any user name; others
get 401. That covers the page, its data, `/admin/`, `/metrics`, `/status` and
`/`. A proxy that signs staff in can add the key to the requests it forwards.
`X-Forwarded-User`, `X-Forwarded-Email`, `X-Auth-Request-User` and
`X-Auth-Request-Email` record who created or revoked a token; they grant no
access. See [configuration.md](configuration.md#router).

## Opening it

Router on the local machine:

```sh
open http://127.0.0.1:9090/
```

Router on another host:

```sh
ssh -N -L 9090:127.0.0.1:9090 <router-host>
```

Router in Kubernetes:

```sh
kubectl -n <namespace> port-forward deploy/<router-deployment> 9090:9090
```

Then open <http://127.0.0.1:9090/>. The page refreshes every 30 seconds.

With `LLM_ROUTER_ADMIN_KEY_FILE`, a browser needs the key added, as by the
proxy; `curl` sends it with `-H "Authorization: Bearer $KEY"`.

## What it shows

The time range (last hour, day or week) applies to every tab. Where the router
has data for less than the range, the page says where its figures start.

**Models**: workers in service, starting and waiting for a machine; busy slots;
waiting requests by priority; demand and capacity in GPUs of the model's
reference hardware; requests per minute over the last 5 minutes; requests,
failures (status 500 and above), time to first token, queue wait and worker
startup over the time range. A deployments table gives the same worker counts per
deployment, the users and gateways a restricted deployment allows, and the usual
startup time. Charts per model show requests per minute,
median time to first token and waiting requests over the time range.

**Workers**: one row per worker job: model, deployment, machine, hardware,
status, time in service, slots, running requests, the speeds its benchmark
measured, and its speed on real requests compared with the usual speed of its
hardware.

**Usage**: per user and model, GPU time in the time range and the share of the
model's GPU time; prompt, cached prompt and output tokens in the time range;
weight; recent use, the decayed average that orders users; GPU time received
since the router started compared with a fair share; running and waiting
requests. Only GPU time counts toward fair share.

**Access**: the API tokens, active ones by default, with who created each and
when it was last used; a form to create one, choosing its models and the models
it may keep warm from those configured, whose secret is shown once with a button
to copy it; a button to revoke one; and the warm leases in force, with who holds each and when it
ends. See [API tokens](../README.md#api-tokens). Where a proxy keeps `/admin/`
from the viewer, or asks for a separate sign-in, the tab says so instead.

## Building it

The pages are a [Next.js](https://nextjs.org) app in `frontend/`, built as static
files and embedded in the router. `make` builds them, which needs Node.js 24;
`make build` embeds the last ones built. A router built without them, as by a plain
`go build`, serves a placeholder.

To work on them, run a router, then in `frontend/`:

```sh
npm ci
npm run dev          # the stats page, at http://localhost:3000/ui/
npm run dev:public   # the public page, at http://localhost:3000/public/
```

The pages reload as you edit them and read their data from the router's admin
listener at `ROUTER_ADMIN_URL` (default `http://127.0.0.1:9090`). For a router
with `LLM_ROUTER_ADMIN_KEY_FILE`, set `ROUTER_ADMIN_KEY` to one of its keys; the
dev server sends it as the bearer credential on requests for the stats page's
data and `/admin/`, when reached at `localhost`, `127.0.0.1` or `[::1]`. The
public page's requests never carry it.
The dev server listens on 127.0.0.1 only: it passes token management through to
the router.
`make ui-check` lints, type-checks and tests them. `go test -tags embed_frontend`
needs the pages built first, with `make ui`.

## Data

`GET /ui/api/stats?window=hour|day|week` returns the page's data as JSON.

Request counts and latencies come from the router's Prometheus series, sampled
every 30 seconds and kept in memory: every 30 seconds for a day and every 10
minutes for 8 days. They start again when the router restarts.

GPU time and tokens per user come from totals recorded in the state database
every 5 minutes and kept for 8 days, so the usage figures survive a restart and are
accurate to about 5 minutes.
