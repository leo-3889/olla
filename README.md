# Olla (fork)

An independent fork of [thushan/olla](https://github.com/thushan/olla), a proxy and load balancer
for LLM backends. It is based on upstream `v0.2.0` plus later upstream fixes. For what Olla is and
how its core works, read the [upstream README](readme.md); this file covers only what differs.

**[How to build, configure and check this fork](docs/content/getting-started/fork.md)**

## Why this fork exists

Upstream Olla routes well when any backend can serve any request equally. This fork is for a small
group of self-hosted GPU machines that serve long agent conversations, where that is not true:

- **Moving a conversation is expensive.** The backend that answered the last turn has the prompt
  cached. Another one has to process it again, which takes minutes at 100k tokens. The fork keeps
  each conversation on its backend, however long it gets.
- **Connection counts do not show how busy a GPU is.** One long prompt can fill an engine that
  holds a single connection. The fork asks the engines for their load before placing a new
  conversation.
- **A busy backend is not a broken one.** The fork keeps sending work to slow or queueing machines
  instead of treating them as down, and can try another backend when one refuses a request.
- **Backends change models while running.** The fork notices when a model is swapped, and an alias
  follows whichever of its models is loaded.
- **Operators need numbers.** Tokens, speed, queue, power and cost per machine and per model are on
  the built-in dashboard, and a missing measurement shows as a dash, never as zero.

If you run one backend, or short stateless requests, use upstream.

## What it adds

| Area | Addition |
|---|---|
| **Load balancing** | `least-load` strategy that asks each engine for its load · even rotation between backends of equal priority |
| **Sticky sessions** | One key per conversation, taken from its first user message · works for long prompts · short outages do not move a conversation |
| **Failover** | `retry_on_status`: try the next backend on chosen status codes, before any byte reaches the client |
| **Health** | `busy` grading from the engine's queue, still routable · optional overall status based on the models you care about |
| **Models** | Aliases appear in model lists with what they support · image and audio support, including Anthropic image messages |
| **Dashboard** | Engine speed, cache and queue · per-model figures since start · power, cost and GPU views from InfluxDB |
| **Access** | `gate_internal_api`: apply the dashboard's address and host rules to `/internal/*` and `/version` |

## What behaves differently without any configuration

Most additions are off until you enable them. These are not:

- Endpoints are health-checked on a 5 second cycle; upstream uses 30 seconds. An endpoint's own
  `check_interval` still applies when it is longer.
- The `priority` strategy rotates evenly between equal backends; upstream picks at random by weight.
- Status and `endpoints_up` count busy endpoints as up.
- An unknown name in `sticky_sessions.key_sources` stops startup instead of being ignored.
- With `runtime_metrics` enabled on an endpoint, it is marked busy from 8 queued
  requests (`proxy.busy_queue_depth`, `0` turns this off).

## Relation to upstream

`main` is upstream's history with the fork's commits on top, one per feature or topic:

```bash
git remote add upstream https://github.com/thushan/olla.git && git fetch upstream
git log --oneline upstream/main..main
```

`main` is rebased when upstream moves, so its history can be rewritten: pin a commit if you depend
on it. There are no releases or container images of the fork. Upstream's installer, `go install`
command and `ghcr.io/thushan/olla` images give you upstream, without these changes.

The `pr/*` branches hold earlier, single-feature versions based on older upstream code:

| Branch | Upstream issues |
|---|---|
| `pr/balancer-tier-rotation` | [84](https://github.com/thushan/olla/issues/84) |
| `pr/sticky-conversation-key` | [216](https://github.com/thushan/olla/issues/216), [226](https://github.com/thushan/olla/issues/226) |
| `pr/health-load-aware` | [166](https://github.com/thushan/olla/issues/166), [216](https://github.com/thushan/olla/issues/216), [226](https://github.com/thushan/olla/issues/226) |
| `pr/retry-on-status` | [193](https://github.com/thushan/olla/issues/193) |
| `pr/gate-internal-api` | [214](https://github.com/thushan/olla/issues/214) |
| `pr/anthropic-vision` | [115](https://github.com/thushan/olla/issues/115) |
| `pr/audio-multipart` | |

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

Apache 2.0, like upstream. See [LICENSE](LICENSE).
