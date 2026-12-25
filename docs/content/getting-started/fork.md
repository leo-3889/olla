---
title: Using This Fork - Olla
description: Build, configure and check the Olla fork for self-hosted GPU backends - least-load balancing, sticky conversations, failover and engine metrics.
keywords: olla fork, least-load, sticky sessions, busy grading, retry_on_status, model aliases, runtime metrics
---

# Using this fork

This page covers what is specific to the fork: building it, turning its features on, and checking
that they work. The other pages describe Olla in general. For why the fork exists and what it
changes without configuration, see the
[README](https://github.com/leo-3889/olla#why-this-fork-exists).

## Build it

The fork has no releases or container images. Upstream's installer, `go install` and
`ghcr.io/thushan/olla` images install upstream Olla.

You need Git, Make, [Go](https://go.dev/dl/) 1.27 or later and [Bun](https://bun.sh), plus Docker
for the image.

=== "Binary"

    ```bash
    git clone https://github.com/leo-3889/olla.git
    cd olla
    make build
    ./bin/olla --version
    ```

=== "Docker image"

    ```bash
    git clone https://github.com/leo-3889/olla.git
    cd olla
    make docker-build-local
    docker tag ghcr.io/thushan/olla:local-amd64 olla-fork:local
    ```

    The Makefile keeps upstream's image name, so the last line gives yours its own. For ARM, use
    `make docker-build-local-arm64` and the `local-arm64` tag.

## Configure it

An existing upstream configuration works unchanged. This example turns on the main features for two
machines. Replace the addresses and model names, and save it as `olla.yaml`:

```yaml
server:
  host: "0.0.0.0"
  port: 40114

proxy:
  engine: "olla"
  load_balancer: "least-load"      # new conversations go to the least busy backend
  load_probe:
    enabled: true                  # needed: without it, least-load acts like priority
  sticky_sessions:
    enabled: true                  # later turns stay on the backend that has them cached
    idle_ttl_seconds: 3600
  retry_on_status: [503]           # try another backend when one refuses
  busy_queue_depth: 4              # mark a backend busy from 4 queued requests
  response_header_timeout: 15m     # see "Long prompts" below
  read_timeout: 15m

discovery:
  type: "static"
  static:
    endpoints:
      - url: "http://10.0.0.11:8000"
        name: "gpu-a"
        type: "vllm"
        priority: 100
        health_check_url: "/health"
        model_url: "/v1/models"
        check_interval: 5s
        check_timeout: 3s
        runtime_metrics:
          enabled: true
      - url: "http://10.0.0.12:8080"
        name: "gpu-b"
        type: "llamacpp"
        priority: 100              # same priority: both share the work
        health_check_url: "/health"
        model_url: "/v1/models"
        check_interval: 5s
        check_timeout: 3s
        runtime_metrics:
          enabled: true

model_aliases:
  chat:                            # clients ask for "chat"
    - my-large-model
    - my-small-model
```

Check the file, then start Olla:

=== "Binary"

    ```bash
    ./bin/olla --config olla.yaml --validate-config
    ./bin/olla --config olla.yaml
    ```

=== "Docker"

    ```bash
    docker run --rm -v "$PWD/olla.yaml:/config/olla.yaml:ro" \
      -e OLLA_CONFIG_FILE=/config/olla.yaml olla-fork:local --validate-config

    docker run -d --name olla -p 40114:40114 -v "$PWD/olla.yaml:/config/olla.yaml:ro" \
      -e OLLA_CONFIG_FILE=/config/olla.yaml olla-fork:local
    ```

Point OpenAI clients at `http://<host>:40114/olla/openai/v1` and Anthropic clients at
`http://<host>:40114/olla/anthropic`.

## How a request is routed

1. **Alias.** `chat` becomes a model that a running backend serves. If one backend has several of
   the listed models loaded, the first in the list wins.
2. **Sticky session.** A known conversation goes to the backend that has it cached.
3. **Priority.** For a new conversation, only the highest `priority` that is available competes.
   Lower ones are used when it is down.
4. **Load.** Among those, the backend holding the fewest requests wins.

If a conversation's backend goes away, another takes over and keeps it. Should the first return
within 2 minutes, the conversation goes back to it.

## Check that it works

Send a request and look at the response headers:

```bash
curl -s -D - -o /dev/null http://localhost:40114/olla/openai/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model": "chat", "max_tokens": 5, "messages": [{"role": "user", "content": "hello"}]}' \
  | grep -i x-olla
```

| Header | Meaning |
|---|---|
| `X-Olla-Endpoint` | The backend that answered |
| `X-Olla-Model` | The model you asked for. With an alias, the `model` field of the reply names the one that answered |
| `X-Olla-Sticky-Session` | `miss` for a new conversation, `hit` once it is pinned, `bypass` or `repin` when its backend was away, `no_key` if it could not be identified |

Run it twice: the second answer should show `hit` and the same endpoint. To see everything at once:

```bash
curl -s http://localhost:40114/internal/status            # overall status
curl -s http://localhost:40114/internal/status/endpoints  # each backend
curl -s http://localhost:40114/internal/stats/models      # per model, since start
curl -s http://localhost:40114/internal/stats/sticky      # hits, misses, no_key
```

The dashboard is at `http://localhost:40114/internal/ui/`. It only accepts local addresses until
you [widen access](../configuration/dashboard.md#widening-access), which Docker also needs.

## Things to know

**Long prompts.** Some engines send nothing, not even headers, until the first token. Reading a
long prompt can take minutes, and the default `response_header_timeout` of 30 seconds ends the
request first. Set it, and `read_timeout`, above your slowest first token. Clients and other proxies
have their own limits too.

**Load needs a source.** `least-load` reads `in_flight` from the engine's `/health`, or else the
Radiance, vLLM, llama.cpp or Halogen gauges in `/metrics`. llama.cpp only serves `/metrics` when
started with `--metrics`. A backend that reports neither ranks behind those that do.

**Busy marking depends on the metrics source.** A busy backend stays in use but gets fewer new
conversations when the load is otherwise equal. When Olla reads the engines itself (the default), it
counts Radiance's request queue and vLLM's waiting requests; llama.cpp and Halogen are never marked
busy. With [InfluxDB](../configuration/reference.md#dashboard-metric-source) as the source it counts
running and waiting requests, for those two as well. `least-load` does not depend on this.

**Metrics need a known engine.** With `type: "openai-compatible"`, set `runtime_metrics.kind` to
`vllm`, `llamacpp` or `radiance`, or the endpoint is not sampled.

**Retries repeat work.** Add a status to `retry_on_status` only if your backends send it *before*
they start on the prompt.

**Images.** Vision support is detected where the engine reports it. Where it does not, declare it
with [`model_capabilities`](../configuration/reference.md#model-capabilities-configuration).

**Exposure.** Olla has no login. Keep the port on a trusted network, and set
`dashboard.gate_internal_api: true` to restrict `/internal/*` and `/version` as well.

## Update

`main` can be rewritten when upstream moves, so reset to it instead of merging. This discards local
changes to tracked files; keep your configuration outside the checkout.

```bash
git fetch origin
git reset --hard origin/main
```

Then build again. Settings that Olla does not recognise are listed in a startup warning.

## Read more

- [Least-load balancing](../concepts/load-balancing.md#least-load)
- [Sticky sessions](../concepts/sticky-sessions.md)
- [Model aliases](../concepts/model-aliases.md)
- [Dashboard](../configuration/dashboard.md) and
  [runtime metrics](../configuration/reference.md#endpoint-runtime-metrics-runtime_metrics)
- [Power, cost and GPU data from InfluxDB](../configuration/reference.md#dashboard-metric-source)
- [Full configuration reference](../configuration/reference.md)
