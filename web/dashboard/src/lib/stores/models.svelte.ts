// The two pollers behind ModelsPanel; both run only while it is open.
//
// `models` is what the backends currently offer (/internal/status/models).
// Detailed/grouped form is requested so the panel can render family groups
// without client re-group.
//
// `modelUsage` is the traffic each model has received since Olla started
// (/internal/stats/models), including models no longer offered.
import type { ModelStatusResponse, ModelUsageResponse } from '../types';
import { createPollStore } from './poll-store.svelte';
import { bootstrap } from './bootstrap.svelte';

const MODELS_INTERVAL_MS = 15000;
// detailed=true (not =1): the handler compares against the literal "true".
// group=family populates model_groups so the panel can render families.
const STATUS_URL = '/internal/status/models?detailed=true&group=family';
const USAGE_URL = '/internal/stats/models?include_endpoints=true';

const intervalMs = () => bootstrap.config.poll_ms.models || MODELS_INTERVAL_MS;

export const models = createPollStore<ModelStatusResponse>({
  name: 'models',
  url: STATUS_URL,
  intervalMs,
});

export const modelUsage = createPollStore<ModelUsageResponse>({
  name: 'model-usage',
  url: USAGE_URL,
  intervalMs,
});
