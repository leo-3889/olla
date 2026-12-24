<script lang="ts">
  // Traffic per model since Olla started. Polls only while mounted.
  import { modelUsage } from '../lib/stores/models.svelte';
  import SortableTable from './SortableTable.svelte';
  import type { Column } from './SortableTable.svelte';
  import StatusBanner from './StatusBanner.svelte';
  import { fmtAgo, fmtInt, fmtMs, fmtPct, fmtTokens } from '../lib/format';
  import { getNow as liveNow } from '../lib/clock.svelte';
  import type { ModelEndpointUsage, ModelUsage } from '../lib/types';

  $effect(() => {
    modelUsage.start();
    return () => modelUsage.stop();
  });

  // Omit<> rather than an intersection: see ModelRow in ModelsPanel.
  type UsageRow = Omit<ModelUsage, never> & {
    requests: number;
    success_pct: number | null;
    cached_pct: number | null;
    nodes: ModelEndpointUsage[];
  };

  const now = $derived(liveNow());
  const since = $derived(fmtAgo(modelUsage.data?.since, now));
  const rows = $derived((modelUsage.data?.models ?? []).map(toRow));

  const columns: Column[] = [
    { key: 'name', label: 'Model', sortable: true, sticky: true, title: 'Name sent to the backend. Requests to an alias count under the model that served them.' },
    { key: 'requests', label: 'Requests', sortable: true, num: true, align: 'right', title: 'Successful, failed and cancelled. A request that fails over to another node counts once per attempt.' },
    { key: 'success_pct', label: 'Success', sortable: true, num: true, align: 'right', title: 'Cancelled requests are left out.' },
    { key: 'failed_requests', label: 'Failed', sortable: true, num: true, align: 'right' },
    { key: 'aborted_requests', label: 'Cancelled', sortable: true, num: true, align: 'right', title: 'The client hung up before the answer was complete.' },
    { key: 'avg_latency_ms', label: 'Avg', sortable: true, num: true, align: 'right', title: 'Average total time of successful requests.' },
    { key: 'p95_latency_ms', label: 'p95', sortable: true, num: true, align: 'right', title: '95% of successful requests took less than this. Estimated from a sample.' },
    { key: 'avg_ttft_ms', label: 'First token', sortable: true, num: true, align: 'right', title: 'Average wait for the first data of a streamed answer, queueing included.' },
    { key: 'tokens_per_second', label: 'Tok/s', sortable: true, num: true, align: 'right', title: 'Output tokens per second of generation, per request.' },
    { key: 'input_tokens', label: 'Tokens in', sortable: true, num: true, align: 'right' },
    { key: 'output_tokens', label: 'Tokens out', sortable: true, num: true, align: 'right' },
    { key: 'cached_pct', label: 'Cached', sortable: true, num: true, align: 'right', title: 'Share of input tokens the backend reused from its cache.' },
    { key: 'last_requested_at', label: 'Last used', sortable: true },
    { key: 'nodes', label: 'Nodes', sortable: false, align: 'right', title: 'Completed requests per node; cancelled ones are left out.' },
  ];

  function toRow(m: ModelUsage): UsageRow {
    return {
      ...m,
      requests: m.total_requests + m.aborted_requests,
      success_pct: m.total_requests ? (m.successful_requests / m.total_requests) * 100 : null,
      cached_pct: m.input_tokens ? ((m.cached_tokens ?? 0) / m.input_tokens) * 100 : null,
      nodes: Object.values(m.endpoint_breakdown ?? {}).sort((a, b) => b.request_count - a.request_count),
    };
  }

  const known = (v: number | null | undefined, fmt: (n: number) => string): string =>
    v === null || v === undefined ? '—' : fmt(v);

  function coverage(m: UsageRow): string {
    return `Token counts reported for ${fmtInt(m.token_requests)} of ${fmtInt(m.successful_requests)} successful requests`;
  }
</script>

<section class="model-usage" aria-labelledby="model-usage-title">
  <div class="section-head">
    <h2 id="model-usage-title">Since olla started</h2>
    {#if since}<span class="section-note">{since}</span>{/if}
  </div>
  <StatusBanner store={modelUsage} />
  <div data-state={modelUsage.status === 'error' || modelUsage.status === 'stale' ? modelUsage.status : null}>
    {#if rows.length}
      <SortableTable {columns} {rows} initialSort={{ key: 'requests', dir: 'desc' }} rowId={(m) => m.name}>
        {#snippet rowSnippet({ row: m, cellClass })}
          <td class="col-sticky"><strong>{m.name}</strong></td>
          <td class={cellClass('requests')}>{fmtInt(m.requests)}</td>
          <td class={cellClass('success_pct')}>{known(m.success_pct, fmtPct)}</td>
          <td class={cellClass('failed_requests')}>{fmtInt(m.failed_requests)}</td>
          <td class={cellClass('aborted_requests')}>{fmtInt(m.aborted_requests)}</td>
          <td class={cellClass('avg_latency_ms')}>{known(m.avg_latency_ms, fmtMs)}</td>
          <td class={cellClass('p95_latency_ms')}>{known(m.p95_latency_ms, fmtMs)}</td>
          <td class={cellClass('avg_ttft_ms')}>{known(m.avg_ttft_ms, fmtMs)}</td>
          <td class={cellClass('tokens_per_second')}>{known(m.tokens_per_second, (n) => n.toFixed(1))}</td>
          <td class={cellClass('input_tokens')} title={coverage(m)}>{known(m.input_tokens, fmtTokens)}</td>
          <td class={cellClass('output_tokens')} title={coverage(m)}>{known(m.output_tokens, fmtTokens)}</td>
          <td class={cellClass('cached_pct')} title={coverage(m)}>{known(m.cached_pct, fmtPct)}</td>
          <td>{fmtAgo(m.last_requested_at, now) || '—'}</td>
          <td class={cellClass('nodes')}>
            {#if m.nodes.length}
              <div class="endpoint-pills">
                {#each m.nodes as n (n.endpoint_name)}
                  <span class="pill" title="{fmtPct(n.success_rate)} success, {n.average_latency} average">{n.endpoint_name} {fmtInt(n.request_count)}</span>
                {/each}
              </div>
            {:else}—{/if}
          </td>
        {/snippet}
      </SortableTable>
    {:else if modelUsage.hasData}
      <p class="panel-intro">No model has received a request yet.</p>
    {:else if modelUsage.status === 'loading'}
      <p class="panel-intro">loading…</p>
    {/if}
  </div>
</section>

<style>
  .model-usage {
    margin-bottom: 24px;
  }
</style>
