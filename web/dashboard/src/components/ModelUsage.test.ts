import { flushSync, mount, unmount } from 'svelte';
import { describe, it, expect, afterEach, vi } from 'vitest';
import { modelUsage } from '../lib/stores/models.svelte';
import ModelUsage from './ModelUsage.svelte';

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  component = undefined;
  document.body.innerHTML = '';
});

async function show(body: unknown, ready: () => void) {
  global.fetch = vi.fn(async () => ({
    status: 200,
    ok: true,
    headers: { get: () => null },
    json: async () => body,
  })) as unknown as typeof fetch;
  component ??= mount(ModelUsage, { target: document.body });
  modelUsage.refresh();
  await vi.waitFor(() => {
    flushSync();
    ready();
  });
}

const cells = (name: string) => {
  const tr = [...document.querySelectorAll('tbody tr')].find((r) => r.querySelector('strong')?.textContent === name);
  return [...(tr?.querySelectorAll('td') ?? [])].map((td) => td.textContent?.trim());
};

const since = new Date(Date.now() - 3 * 3600_000 - 5000).toISOString();
const busy = {
  name: 'busy',
  total_requests: 200,
  successful_requests: 199,
  failed_requests: 1,
  aborted_requests: 4,
  last_requested_at: new Date().toISOString(),
  avg_latency_ms: 5100,
  p95_latency_ms: 23600,
  avg_ttft_ms: 420,
  tokens_per_second: 81.26,
  token_requests: 150,
  input_tokens: 2_000_000,
  output_tokens: 45_600,
  cached_tokens: 500_000,
  endpoint_breakdown: {
    b: { endpoint_name: 'node-b', request_count: 20, success_rate: 100, average_latency: '1.0s' },
    a: { endpoint_name: 'node-a', request_count: 180, success_rate: 99.4, average_latency: '5.5s' },
  },
};
const aborted = {
  name: 'aborted-only',
  total_requests: 0,
  successful_requests: 0,
  failed_requests: 0,
  aborted_requests: 1,
  token_requests: 0,
  last_requested_at: new Date().toISOString(),
};

describe('ModelUsage', () => {
  it('shows each model with its figures, busiest first', async () => {
    await show({ since, models: [aborted, busy] }, () => expect(cells('busy').length).toBe(14));

    expect(document.querySelector('.section-note')?.textContent).toBe('3h ago');
    expect(document.querySelector('tbody strong')?.textContent).toBe('busy');
    const row = cells('busy');
    expect(row.slice(0, 5)).toEqual(['busy', '204', '99.5%', '1', '4']);
    expect(row.slice(5, 12)).toEqual(['5.1s', '23.6s', '420ms', '81.3', '2.0M', '45.6K', '25.0%']);
    expect(row[13]).toMatch(/^node-a 180\s*node-b 20$/);
    expect(document.querySelector('td[title*="150 of 199"]')).not.toBeNull();
  });

  it('shows a dash, not zero, for what is unknown', async () => {
    await show({ since, models: [aborted] }, () => expect(cells('aborted-only').length).toBe(14));
    expect(cells('aborted-only').slice(0, 12)).toEqual(['aborted-only', '1', '—', '0', '1', '—', '—', '—', '—', '—', '—', '—']);
  });

  it('drops old rows after a restart and says when nothing has run', async () => {
    await show({ since, models: [busy] }, () => expect(cells('busy').length).toBe(14));
    await show({ since: new Date().toISOString(), models: [] }, () =>
      expect(document.body.textContent).toContain('No model has received a request yet.')
    );
    expect(document.querySelector('table')).toBeNull();
  });
});
