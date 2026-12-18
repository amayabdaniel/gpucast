# gpucast

Kubernetes-native inference cost tracking.

Cost per request. Per model. For self-hosted GPU inference.

Per-tenant attribution is not sourced from vLLM (its `/metrics` is process-level and carries no tenant identity); it belongs at the audit-consumer layer — e.g., gpudab reading the modelgate audit stream, where every request has a tenant field.

## The problem

Teams spend $5K-50K/month on GPU inference and can't answer "what does this model cost per request?" Kubecost tracks node costs. LiteLLM estimates token costs. Nobody connects: request → GPU time → dollars → tenant.

## How it works

```
  vLLM /metrics ──────▶ gpucast ──────▶ Prometheus ──────▶ Grafana
  (tokens, latency,      (correlate      (store)           (dashboards
   GPU cache, queue)       + cost calc)                     + alerts)
```

gpucast scrapes your vLLM Prometheus endpoint, correlates request metrics with GPU costs, and exports inference-specific metrics that Kubecost and standard tools don't provide.

## Quick start

```bash
# Standalone
go install github.com/amayabdaniel/gpucast@latest
gpucast --vllm-endpoint=http://vllm-svc:8000/metrics --gpu-hourly-rate=0.80 --model=qwen3-8b

# Helm (with Prometheus Operator)
helm install gpucast deploy/helm/gpucast/ -n monitoring --create-namespace
```

## Metrics exported

| Metric | Type | What it tracks |
|---|---|---|
| `gpucast_inference_cost_usd` | Gauge | Current-scrape lifetime cost in USD, by model and tenant. Fragile across vLLM restarts (vLLM's counters reset and this gauge collapses) — prefer `inference_cost_usd_total` for alerting and budgets. Kept for dashboards that plot it directly. |
| `gpucast_inference_cost_usd_total` | Counter | Cumulative inference cost across all scrapes, delta-accumulated so vLLM restarts don't erase prior spend. This is the metric to alert on, rate() in Grafana, or roll up for budgets. |
| `gpucast_gpu_seconds_per_request_mean` | Gauge | Per-scrape mean GPU-seconds per request (gpucast has no per-request signal; this is EstimatedGPUSeconds / RequestsTotal, not a distribution) |
| `gpucast_tokens_per_gpu_dollar` | Gauge | Token throughput efficiency — higher = cheaper |
| `gpucast_inference_requests_total` | Counter | Request count by model, tenant, status |
| `gpucast_tokens_processed_total` | Counter | Tokens by model, tenant, direction (prompt/completion) |
| `gpucast_ttft_p50_seconds` | Gauge | Time to first token, p50, from vLLM's own aggregate (not a histogram quantile) |
| `gpucast_ttft_p95_seconds` | Gauge | Time to first token, p95, from vLLM's own aggregate |
| `gpucast_ttft_p99_seconds` | Gauge | Time to first token, p99, from vLLM's own aggregate |
| `gpucast_vllm_kv_cache_usage_percent` | Gauge | vLLM KV-cache occupancy (NOT GPU compute utilization — gpucast scrapes vLLM /metrics, not SM counters) |

## Grafana dashboard

Ships with a 7-panel dashboard:

| Panel | Visualization |
|---|---|
| Inference Cost per Model | Time series (USD/request) |
| GPU Seconds per Request (per-scrape mean) | Time series |
| Tokens per GPU Dollar | Stat with thresholds (red/yellow/green) |
| vLLM KV Cache Usage | Gauge (0-100%, high = memory pressure) |
| Requests per Model | Time series (req/s, 5m rate) |
| Time to First Token (p50/p95/p99) | Time series |
| Tokens Processed (prompt vs completion) | Time series |

Auto-provisioned via ConfigMap when `grafanaDashboard.enabled: true`.

## Alert rules

Ships with PrometheusRule alerts:

| Alert | Condition | Severity |
|---|---|---|
| InferenceCostSpike | Per-request cost rate > $0.05/request for 5m (rate-based: cost accrued per 5m window ÷ requests served in that window, so the stale-lifetime-gauge misfire that the earlier `> $0.10` version had is gone) | Warning |
| HighTimeToFirstToken | TTFT p95 > 2s for 5m | Warning |
| SlowInferenceRequests | Mean GPU sec/request > 5s for 5m | Warning |
| LowTokenEfficiency | < 5000 tokens per GPU dollar for 10m | Warning |

## Security

- Pod runs as non-root (uid 65532), seccomp RuntimeDefault, drop all capabilities
- Read-only root filesystem
- NetworkPolicy: only Prometheus ingress, only inference endpoint egress
- Endpoint URL validation (scheme, path, traversal checks)
- GPU hourly rate bounds checking

## Related projects

- [inferctl](https://github.com/amayabdaniel/inferctl) — deploy the models gpucast monitors
- [modelgate](https://github.com/amayabdaniel/modelgate) — secure the inference API gpucast tracks

## Tests

```bash
make test    # go test ./... -v -count=1
make build   # builds to bin/gpucast
```

**50 top-level tests** across **3 packages with tests** (`pkg/collector`,
`pkg/dockerinfra`, `pkg/metrics`; `main` has none), 0 subtests, 0 FAIL,
0 SKIP — measured 2026-12-18. It was 43 on 2026-12-14, and before that the
figure read "45 tests across 2 packages" with both halves drifted. The +7 is
`pkg/metrics/forecast_epoch_test.go` (see below).

Reproduce the labels rather than trusting the number:

```bash
out=$(go test ./... -count=1 -v 2>&1)
echo "packages with tests: $(echo "$out" | grep -cE '^ok ')"
echo "top-level:           $(echo "$out" | grep -c '^--- PASS')"
echo "subtests:            $(echo "$out" | grep -cE '^    --- PASS')"
echo "FAIL/SKIP:           $(echo "$out" | grep -cE '^(--- |    --- )(FAIL|SKIP)')"
```

A bare "N tests" is ambiguous between top-level tests, subtest leaves and
assertions, and the three diverge as soon as anyone adds a table test — which is
how this line came to be wrong in both numbers at once.

## Cost forecasting is not wired

`pkg/metrics/forecast.go` (`CostForecaster`) has **zero production callers** —
`grep -rn NewCostForecaster` finds only its own definition and its tests. It
exports no Prometheus metric, `main.go` never constructs it, and nothing in the
metrics table above comes from it. Whether it gets wired or deleted is a
product call; what follows is what was wrong with it either way, because the
alternative was that it gets wired later and ships these.

Three defects, all measured 2026-12-18 and all previously green:

| | before | after |
|---|---|---|
| Monthly projection | `rate * 24 * 30` → **$720.00** at $1/hr | `rate * 24 * AvgDaysPerMonth` (365.25/12) → **$730.50** |
| Rate after a vLLM counter reset | **$0.100/hr** against a true $1.000/hr | **$1.000/hr** |
| `DaysUntilBudget` | **0.0** for three different states | 0.0 plus a `Status` that names which |

- **The month.** 30 days under-reports by **1.44%**, every month, in the
  direction that does not warn you. inferctl's `cost` command already carries
  `AvgDaysPerMonth = 30.4375` for exactly this (its STATUS.md records the same
  1.4% figure), so the constant existed in a sibling repo and not here.
- **The counter reset.** The README's own `inference_cost_usd` row says vLLM's
  counters reset on restart, so this is the expected condition, not an edge
  case. The old code *detected* the reset (`if costDelta < 0 { costDelta =
  last.costUSD }`) and then divided the post-reset cost by the **pre-reset**
  elapsed time. On samples `$90 @ 0h, $99 @ 9h, $1 @ 10h` it reported
  $0.100/hr where the truth was $1.000/hr — a 10× under-report, and the factor
  is `elapsed_total / elapsed_since_reset`, so it is unbounded. The rate is now
  taken from the current counter epoch, and `Confidence` counts that epoch's
  samples rather than every retained one (twenty readings of a counter that has
  since restarted used to report "high").
- **The three zeroes.** `DaysUntilBudget` was 0.0 for *no budget configured*,
  *budget already exceeded*, and *spending nothing, infinite runway*. An alert
  on `days_until_budget < 1` fires on all three, two of which are the cases
  that most need not to page anyone. `ForecastResult.Status` now names the
  state; read it before reading the number.

**Why none of this was caught:** the tests were too loose to see it.
`TestCostForecaster_BasicForecast` asserted the monthly projection in
`[600, 840]` — ±17% around $720 — a band that admits both constants, so it
could not distinguish the thing it looked like it was checking. There was no
counter-reset test at all. And `TestCostForecaster_ZeroBudget` asserted
`DaysUntilBudget == 0` under the name "no budget set", which is the defect's
own specification: the value is right, and it is right for three states.

## License

Apache 2.0
