# Timestral for Grafana

Forecast your existing metrics with a [Mistral Timestral](https://github.com/mistralai/timestral) model, self-hosted or hosted. Choose a datasource, enter its usual query, and pick a forecast duration.

![Timestral demo](docs/demo.jpg)

## Try it

Requires Docker Compose with 4 CPU cores and 8 GB RAM available.

```sh
git clone https://github.com/antoinerrr/grafana-timestral.git
cd grafana-timestral
docker compose up --build -d --wait
```

Open [localhost:3000](http://localhost:3000). The demo includes synthetic data, forecasts, historical validation and a working example alert rule. It has no login and binds only to localhost. The first start downloads the model. The CPU image is Linux amd64; Apple Silicon uses emulation.

## Use your own Grafana

Requires **Grafana 13+**, **Node 22+** and **Go 1.27+** to build the plugin.

1. Build:
   ```sh
   (cd plugin && npm ci && npm run build)
   (cd plugin && go build -o "dist/gpx_timestral_$(go env GOOS)_$(go env GOARCH)" ./pkg/plugin)
   ```
2. Copy `plugin/dist/` into Grafana's plugins directory as `antoinerrr-timestral-datasource`. Set `GF_PLUGINS_ALLOW_LOADING_UNSIGNED_PLUGINS=antoinerrr-timestral-datasource` and restart Grafana.
3. Start the service with [Kubernetes below](#kubernetes) or [Docker](service/README.md#run).
4. Add a **Timestral** datasource, enter the service URL, paste a **Grafana service account token** (see [Alerting](#alerting)), and **Save & test**.
5. In a **Time series** panel, select Timestral, choose your source datasource and enter its query. Select **6h** and set the dashboard range to `now-18h` → `now+6h`.

The orange line is the median forecast; blue shows P10–P90. **Historical validation** compares a forecast with withheld observations. **Summary statistics** provides values and error scores.

## Kubernetes

Requires an existing `monitoring` namespace, a default StorageClass and a Linux amd64 node.

```sh
kubectl apply -n monitoring -f https://raw.githubusercontent.com/antoinerrr/grafana-timestral/main/deploy/kubernetes.yaml
kubectl rollout status -n monitoring deployment/timestral --timeout=15m
```

For Grafana in the same cluster, use **`http://timestral.monitoring.svc.cluster.local:8000`**.

The [manifest](deploy/kubernetes.yaml) runs **5M**, requests **2 CPU / 2 GiB**, allows **4 CPU / 8 GiB**, and keeps weights on a **1 GiB PVC**. These are generous starting values; no GPU is needed. The service is internal. Optional API-token setup is in the [service guide](service/README.md#settings).

CI publishes the smoke-tested image to **`ghcr.io/antoinerrr/grafana-timestral:latest`** after changes to `main`. A **`sha-<commit>`** tag is also available for reproducible deployments.

## Hosted inference

The service URL can point at a hosted forecast API instead of a deployment of the service. Set **Endpoint type** to **Hosted API**. The plugin sends one request per series to `POST {url}/api/v1/timeseries/forecast`:

```json
{"horizon": 72, "history": [{"t": 1760000000, "value": 41}]}
```

Each returned point's `low`, `forecast` and `high` become p10, p50 and p90. Bounds are applied client-side, Save & test probes the endpoint with a one-step forecast, and no API token is sent unless you configure one. Historical validation needs held-out observations, which the hosted API does not return: backtest output is empty, and summary statistics show forecast values without validation scores.

Try it without the model container: `docker compose -f compose.hosted.yaml up --build -d --wait` starts Grafana with the plugin and a datasource pointed at the hosted endpoint in `demo/provisioning-hosted/datasources/default.yaml`; edit that file to change the endpoint. It listens on [localhost:3300](http://localhost:3300) so it can run alongside the full demo.

## Settings by metric

Start with **5M, 7 days of history, 5-minute samples, 6h ahead and validation on**. These are starting points from our tests, not universal optima.

| Metric | Guidance |
| --- | --- |
| CPU | Keep 7d / 5m. Finer sampling or 14d history gave only small gains; spikes remained difficult. |
| Memory | Keep 7d / 5m and stable node membership. One-minute sampling did not reliably improve the fit. |
| Storage usage | Good for steady growth. Avoid history spanning a resize; do not extrapolate a short forecast into a disk-full date. |
| Power | Forecast demand levels and uncertainty. More history or finer sampling did not consistently help. |
| Bursty throughput | Query rates rather than counters. Average error can improve while large bursts remain unpredictable. |

One-minute sampling reduced CPU/memory MAE by only **1.9% / 1.4%**, with uncertain gains and **3–4×** the inference time. To try it, set **Sample interval = 60s**, reselect **6h** (**360 forecast and holdout steps**), and check the source's minimum interval. Sampling a five-minute rate every minute still measures a five-minute rate.

Compare several historical ranges: **MAE** should beat **Naive MAE**, which repeats the last value. Check P10–P90 coverage too; 80% is nominal, not guaranteed. History includes the holdout: **24h history − 6h holdout = 18h training**. Set bounds only for known limits, such as 0–100%.

The tests used 28 historical six-hour windows per metric. Shorter horizons did not improve the same lead times. **28M** gained less than 1% on four tested signals at roughly 2.3× the compute cost; **5M** remains the default.

## Alerting

The plugin runs a backend, so Grafana-managed alert rules can query it like any panel does. One-time setup:

1. Create a service account with the **Viewer** role (Administration → Service accounts) and add a token for it. Viewer can query every datasource in the org; scope it down with RBAC (`datasources:query` on specific datasource uids) where you need tighter boundaries.
2. Paste the token into the datasource settings as **Grafana service account token**.
3. Set **Grafana URL** if the address Grafana advertises for itself is not reachable from the plugin backend (reverse proxies, single sign-on, Kubernetes): for example `http://grafana.monitoring.svc.cluster.local:3000`.

Source datasources need a backend component — all of Grafana's bundled ones have one.

Write rules against a single forecast line: set **Forecast output** to `p90`, `p50` or `p10` in the query editor. The all-quantiles output returns three series per refId, and alert expressions cannot pick between them. Turn historical validation off in alert queries: every evaluation runs a fresh forecast, and validation doubles the work.

```yaml
apiVersion: 1
groups:
  - orgId: 1
    name: timestral
    folder: Timestral
    interval: 5m
    rules:
      - uid: demo-forecast-crossing
        title: Demo signal P90 forecast crosses 38 within 6h
        condition: C
        data:
          - refId: A
            relativeTimeRange: { from: 3600, to: 0 }
            datasourceUid: timestral
            model:
              datasource: { type: antoinerrr-timestral-datasource, uid: timestral }
              sourceDatasourceUid: demo-signals
              sourceQuery: { refId: source, scenarioId: predictable_csv_wave }
              historyHours: 168
              stepSeconds: 300
              predictionLength: 72
              backtest: false
              mode: forecast
              quantile: p90
          - refId: B
            relativeTimeRange: { from: 3600, to: 0 }
            datasourceUid: __expr__
            datasource: { type: __expr__, uid: __expr__ }
            model:
              type: reduce
              expression: A
              reducer: max
              settings: { mode: dropNN }
              conditions: []
              intervalMs: 1000
              maxDataPoints: 43200
              orderByTime: STRICT
              datasource: { type: __expr__, uid: __expr__ }
          - refId: C
            relativeTimeRange: { from: 3600, to: 0 }
            datasourceUid: __expr__
            datasource: { type: __expr__, uid: __expr__ }
            model:
              type: threshold
              expression: B
              conditions:
                - type: query
                  evaluator: { type: gt, params: [38] }
                  operator: { type: and }
                  query: { params: [C] }
                  reducer: { type: last, params: [] }
              datasource: { type: __expr__, uid: __expr__ }
              intervalMs: 1000
              maxDataPoints: 43200
        noDataState: OK
        execErrState: KeepLast
        for: 0s
```

`reducer: max` fires when the quantile crosses the threshold anywhere in the horizon; use `last` to fire only when the crossing holds at the horizon's end.

Read it as a forecast crossing: **P90 over the threshold means roughly a one-in-ten modeled chance of breach** within the horizon. For a high-confidence warning, alert on `p10` instead — max(P10) crossing is the 90%-chance signal.

Every evaluation is a fresh forecast (the history window moves each time), so match the group interval to how fast you can actually react. A saturated service answers 503 and the rule errors; keep error handling on **Keep Last State** and raise Grafana's `unified_alerting.timeout` (default 30 s) if evaluations time out. The compose demo provisions a working rule.

## How it works

```text
Grafana datasource → numeric samples → Timestral service → forecast panels and alert rules
```

Queries, labels and credentials stay in Grafana. The service receives values and timestamps. Supports up to 16 numeric time series per query; logs, traces, streaming and public dashboards are unsupported.

For development, run `npm run typecheck && npm test && go test ./...` in `plugin/`. See the [service guide](service/README.md) for its API and tests.

## License

Integration: [Apache-2.0](LICENSE). Model weights: Mistral's **Modified MIT**, including a commercial-license requirement above the stated $20M monthly revenue threshold. See [third-party notices](THIRD_PARTY_NOTICES.md). Independent community project.
