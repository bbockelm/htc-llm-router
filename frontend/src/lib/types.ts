// The data the pages read, as the router sends it.

export interface Dist {
  count: number;
  p50: number | null;
  p90: number | null;
  p99: number | null;
}

export interface Series {
  step_seconds: number;
  t: number[];
  requests_per_minute: (number | null)[];
  ttft_p50_seconds: (number | null)[];
  queued: (number | null)[];
}

export interface Model {
  name: string;
  description?: string;
  min_workers: number;
  max_workers: number;
  workers: Record<string, number>;
  slots: number;
  running: number;
  queued: { interactive: number; batch: number };
  demand_gpus: { interactive: number; batch: number };
  capacity_gpus: number;
  recent_requests_per_minute: number;
  since: string;
  requests: number;
  failed: number;
  time_to_first_token: Dist;
  queue_wait: Dist;
  startup: Dist;
  series: Series;
}

export interface Deployment {
  model: string;
  name: string;
  hardware?: string;
  max_workers: number;
  slots: number;
  workers: Record<string, number>;
  fixed?: boolean;
  allowed_users?: string[];
  allowed_gateways?: string[];
  usual_startup_seconds: number;
  startup_measured: boolean;
}

export interface Worker {
  id: string;
  job?: string;
  model: string;
  deployment: string;
  machine?: string;
  hardware?: string;
  status: string;
  in_service_since?: string;
  slots: number;
  running: number;
  prefill_tps: number | null;
  decode_tps: number | null;
  decode_total_tps: number | null;
  speed_ratio: number | null;
}

export interface UsageRow {
  user: string;
  model: string;
  gpu_seconds: number;
  prompt_tokens: number;
  cached_tokens: number;
  output_tokens: number;
  share: number;
  weight: number;
  recent_gpus: number;
  received_gpu_seconds: number;
  fair_gpu_seconds: number;
  queued: number;
  running: number;
}

export interface Stats {
  generated_at: string;
  started_at: string;
  window: string;
  window_start: string;
  half_life_seconds: number;
  models: Model[];
  deployments: Deployment[];
  workers: Worker[];
  usage: { since: string; rows: UsageRow[] };
}

export type TokenState = 'active' | 'expired' | 'revoked';

export interface Token {
  id: string;
  kind: 'user' | 'gateway';
  user?: string;
  gateway?: string;
  note?: string;
  models: string[];
  warm: string[];
  created_by?: string;
  created_at: string;
  expires_at?: string;
  last_used?: string;
  revoked_by?: string;
  revoked_at?: string;
  state: TokenState;
}

export interface Lease {
  model: string;
  user: string;
  gateway?: string;
  token?: string;
  since: string;
  until: string;
}

export interface PublicTotals {
  measured_since: string;
  usage_since: string;
  requests: number;
  prompt_tokens: number;
  output_tokens: number;
  gpu_hours: number;
  median_time_to_first_token_seconds: number | null;
  median_output_tokens_per_second: number | null;
}

export interface PublicModel {
  name: string;
  description: string;
  context_length: number | null;
  gpus: string[];
  state: 'ready' | 'starting' | 'asleep' | 'unavailable';
  copies_ready: number;
  copies_starting: number;
  starts_in_seconds: number | null;
  waiting_for_gpu: boolean;
  usual_startup_seconds: number | null;
  requests_running: number;
  requests_waiting: { interactive: number; batch: number };
  last_24_hours: PublicTotals;
  last_7_days: PublicTotals;
}

export interface PublicStatus {
  generated_at: string;
  models: PublicModel[];
}
