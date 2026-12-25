# Olla fork for self-hosted GPU machines

An independent fork of [thushan/olla](https://github.com/thushan/olla), the proxy and load balancer
for LLM backends. It adds **load-aware routing, conversations that stay on their machine, and engine
metrics**, for people who run long agent conversations on a few GPUs of their own.

It contains all of upstream `v0.2.0` plus later upstream fixes, and existing upstream configurations
keep working. Olla itself is described in the [upstream README](../readme.md).

**[Build, configure and check it](../docs/content/getting-started/fork.md)** ·
[What it adds](#what-it-adds-to-upstream) · [Differences without configuration](#differences-without-any-configuration)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/models-dark.png">
  <img src="images/models-light.png" alt="Dashboard, Models tab: requests, success, latency, first token, tokens per second, cache share and nodes for each model">
</picture>

<sub>Per-model figures on the dashboard. The machines and models here are simulated.</sub>

## What it adds to upstream

| | Upstream `v0.2.0` | This fork |
|---|---|---|
| **New conversations** | Placed by priority, round robin or number of open connections | Also by [real engine load](../docs/content/concepts/load-balancing.md#least-load): `least-load` counts requests from other clients too, and picks the least busy machine |
| **Full machines** | Requests queue on the preferred machine | They [overflow](../docs/content/concepts/load-balancing.md#least-load) to the next priority once a machine holds `busy_queue_depth` requests |
| **Conversations** | Recognised by a session header, the first bytes of the messages, or the API key | Also by the [first user message](../docs/content/concepts/sticky-sessions.md), so agents that share a system prompt are told apart. A short outage does not move them |
| **Failover** | When the connection fails | Also on status codes you choose, such as `503` ([`retry_on_status`](../docs/content/configuration/reference.md)) |
| **Swapped models** | A model stays listed after its backend stops serving it | It is dropped at the next model refresh, so an [alias](../docs/content/concepts/model-aliases.md) follows the model that is loaded |
| **Aliases** | Not in the model lists | Listed like models, with the image support of the models behind them |
| **Images** | Dropped from Anthropic requests that are translated | Images in user messages are translated for OpenAI-compatible backends, and vision support is detected or declared |
| **Dashboard** | Health, traffic and latency | Also speed, queue and cache [per engine](#engine-metrics), and requests, tokens and first-token time per model |
| **Health** | One rule for the overall status | Can also depend on the success rate, or on the models you name |
| **`/internal/*` API** | `gate_internal_api` exists but has no effect | It works: the dashboard's address and host rules apply |

## Why it exists

Upstream routes well when any backend can serve any request equally. On a few GPU machines with long
conversations that is not true:

- **Moving a conversation is expensive.** The machine that answered the last turn has the prompt
  cached. Another one reads it again, which takes minutes at 100k tokens.
- **Connection counts do not show how busy a GPU is.** Other clients, and requests waiting inside the
  engine, are invisible to a proxy that only counts its own.
- **A busy backend is not a broken one.** It should get less work, not be treated as down.
- **Backends change models while running.** Requests should follow the model that is loaded.

If you run one backend, or short independent requests, use upstream.

## Engine metrics

With `runtime_metrics` enabled, the fork reads vLLM, llama.cpp and Radiance metrics itself. A missing
measurement shows as a dash, never as zero.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/endpoints-dark.png">
  <img src="images/endpoints-light.png" alt="Dashboard, Endpoints tab: generation and prefill speed, running and waiting requests for each machine">
</picture>

<sub>Simulated machines.</sub>

Power, cost and GPU panels exist too, but only read
[an InfluxDB](../docs/content/configuration/reference.md#dashboard-metric-source) that you fill
yourself. The collector that writes those series is not part of this repository.

## Differences without any configuration

Most additions are off until you enable them. These are not:

- Behind a trusted proxy, the client address is the last `X-Forwarded-For` entry, the one your proxy
  added. Upstream takes the first, which a client can forge to get around rate limits.
- Endpoints are health-checked on a 5 second cycle; upstream uses 30 seconds. An endpoint's own
  `check_interval` still applies when it is longer.
- An endpoint that holds 8 requests is only reported as busy when `load_probe` is on. Status,
  `endpoints_up` and `olla_endpoint_up` count busy endpoints as up.
- The `priority` strategy rotates evenly between equal backends; upstream picks at random by weight.
- Swapped models and listed aliases behave as in the table above.
- An unknown name in `sticky_sessions.key_sources` stops startup instead of being ignored.
- The `unique_clients` statistic is gone. Nothing ever filled it, so it always showed 0.

## Relation to upstream

`main` is upstream's history with the fork's commits on top, one per feature or topic:

```bash
git remote add upstream https://github.com/thushan/olla.git && git fetch upstream
git log --oneline upstream/main..main
```

- **`main` can be rewritten** when upstream moves. Pin a commit if you depend on it.
- **There are no releases or images of the fork.** The installer, `go install` and the
  `ghcr.io/thushan/olla` images in the general documentation give you upstream.
- **Report problems upstream only if they also happen there.** Upstream does not support this code.
- **The `pr/*` branches** hold earlier single-feature versions on older upstream code, for upstream
  issues [84](https://github.com/thushan/olla/issues/84),
  [115](https://github.com/thushan/olla/issues/115),
  [166](https://github.com/thushan/olla/issues/166),
  [193](https://github.com/thushan/olla/issues/193),
  [214](https://github.com/thushan/olla/issues/214),
  [216](https://github.com/thushan/olla/issues/216) and
  [226](https://github.com/thushan/olla/issues/226). Use `main` instead.

## Running the tests

With Docker only. Use your own user id: one test fails as root. Run the two one after the other,
since some tests time out on a busy machine.

```bash
mkdir -p .gocache
docker run --rm -u $(id -u):$(id -g) -e HOME=/tmp -e GOPATH=/cache/go -e GOCACHE=/cache/build \
  -e GOFLAGS=-buildvcs=false -v $PWD/.gocache:/cache -v $PWD:/app -w /app \
  golang:1.27-bookworm go test -short ./...

docker run --rm -u $(id -u):$(id -g) -e HOME=/tmp -v $PWD:/app -w /app/web/dashboard \
  oven/bun:1.3.5 sh -c "bun install --frozen-lockfile && bun run test && bun run check"
```

With Go and Bun installed, `make ready` and `make ci-web` also run the linters. `make ready`
reformats files in place.

## Licence

Apache 2.0, like upstream. See [LICENSE](../LICENSE). Olla is the work of
[Thushan Fernando and its contributors](https://github.com/thushan/olla/graphs/contributors).
