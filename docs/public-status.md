# Public status page

The admin listener (`LLM_ROUTER_METRICS_LISTEN`) serves a status page that needs
no sign-in at `/public/`, and its data as JSON at `/public/api/status`. Nothing
else is served under `/public/`.

To publish it, have the ingress forward only the `/public/` prefix to the admin
listener, unchanged. Everything else on the admin listener stays private.

## What it shows

Per model:

- name, description and context length, from the configuration;
- GPU type: the configured hardware of each deployment, or else the hardware
  its copies have reported;
- state: **ready** (a copy answers requests), **starting** (a copy is loading,
  with an estimate of the time left, or waiting for a GPU), or **asleep** (no
  copy; the first request starts one) with the usual startup time, or
  **unavailable** (every deployment is at a fixed address and none answers);
- copies ready and starting;
- requests running, and waiting by priority;
- over the last 24 hours and the last 7 days: requests, prompt tokens, output
  tokens, GPU-hours, median time to first token and median output tokens per
  second.

GPU types, copies and the usual startup count only the model's open
deployments, if it has any, and not its
[restricted ones](configuration.md#restricted-deployments). Requests and use
count every deployment.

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
