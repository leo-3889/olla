import { flushSync, mount, unmount } from 'svelte';
import { describe, it, expect, afterEach } from 'vitest';
import ObserveCost from './ObserveCost.svelte';
import type { ObserveCost as ObserveCostData } from '../lib/types';

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  document.body.innerHTML = '';
});

function mountCost(cost: ObserveCostData) {
  component = mount(ObserveCost, { target: document.body, props: { cost, degraded: false } });
  flushSync();
  return [...document.querySelectorAll('tbody td')].map((td) => td.textContent?.trim() ?? '');
}

describe('ObserveCost per-entry currency', () => {
  it('labels each cell with the entry currency, not the global one', () => {
    const cells = mountCost({
      currency: 'EUR',
      hour: { 'us-box': { cost: 0.25, currency: 'USD', period_status: 'open', period_start: '2026-10-16T09:00:00Z' } },
      day: { 'us-box': { cost: 3.14, currency: 'USD', period_status: 'open', period_start: '2026-10-15T22:00:00Z' } },
    });
    expect(cells[0]).toContain('0.250 USD');
    expect(cells[1]).toContain('3.14 USD');
    expect(cells[0]).not.toContain('EUR');
  });

  it('falls back to the global currency when entries omit it', () => {
    const cells = mountCost({
      currency: 'EUR',
      hour: { 'eu-box': { cost: 0.4, period_status: 'open' } },
      day: {},
    });
    expect(cells[0]).toContain('0.400 EUR');
  });
});

describe('ObserveCost verified share', () => {
  it('shows the verified share beneath each all-interval total', () => {
    const cells = mountCost({
      currency: 'EUR',
      hour: { h395: { cost: 0.0018, verified_cost: 0, period_status: 'open' } },
      day: { h395: { cost: 0.13, verified_cost: 0.015, energy_kwh: 0.483, verified_energy_kwh: 0.057, period_status: 'open' } },
    });
    expect(cells[0]).toContain('verified 0.000 EUR');
    expect(cells[1]).toContain('0.130 EUR');
    expect(cells[1]).toContain('verified 0.015 EUR');
    expect(cells[2]).toContain('0.483 kWh');
    expect(cells[2]).toContain('verified 0.057 kWh');
    expect(document.querySelector('thead')?.innerHTML).not.toContain('Meter-verified energy');
  });

  it('omits the verified line when the rollup does not carry it', () => {
    const cells = mountCost({ currency: 'EUR', hour: { a: { cost: 0.4, period_status: 'open' } }, day: {} });
    expect(cells[0]).not.toContain('verified');
  });
});

describe('ObserveCost dropped disclosure', () => {
  it('names endpoints dropped by the liveness guard', () => {
    mountCost({
      currency: 'EUR',
      dropped: ['ghost-b'],
      hour: { 'live-a': { cost: 0.1, period_status: 'open' } },
      day: {},
    });
    expect(document.querySelector('.section-note')?.textContent).toContain('no current rollup: ghost-b');
  });
});

describe('ObserveCost freshness and emptiness', () => {
  it('stamps the cost-service heartbeat age', () => {
    mountCost({
      currency: 'EUR',
      hour: { 'a': { cost: 0.1, period_status: 'open', age_s: 42 } },
      day: {},
    });
    expect(document.querySelector('.section-note')?.textContent).toContain('42s old');
  });

  it('says so plainly when the window has no rollups', () => {
    mountCost({ currency: 'EUR', hour: {}, day: {} });
    expect(document.querySelector('.observe-empty')?.textContent).toContain('no cost rollups');
  });
});

describe('ObserveCost period failures (audit P2a)', () => {
  it('reads "cost query failed" - never "no rollups yet" - when a period query failed', () => {
    component = mount(ObserveCost, {
      target: document.body,
      props: { cost: { currency: 'EUR', hour: {}, day: {}, errors: ['hour'] }, degraded: true, statusLabel: 'source error' },
    });
    flushSync();
    const text = document.body.textContent ?? '';
    expect(text).toContain('cost query failed (hour)');
    expect(text).toContain('cost query failed: hour');
    expect(text).not.toContain('no cost rollups in the queried window yet');
  });

  it('keeps a real space between the age stamp and the dropped disclosure', () => {
    component = mount(ObserveCost, {
      target: document.body,
      props: { cost: { currency: 'EUR', hour: {}, day: {}, dropped: ['ghost-b'] }, degraded: false, statusLabel: 'stale', ageS: 12 },
    });
    flushSync();
    // Svelte trims whitespace-only text adjacent to block tags; the note
    // must render '... · no current rollup: ...', not 'old· no'.
    expect(document.body.textContent).toMatch(/ · no current rollup: ghost-b/);
  });
});
