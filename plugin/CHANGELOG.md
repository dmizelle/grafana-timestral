# Changelog

## Unreleased

- Run queries in a Go backend and support Grafana-managed alert rules.
- Add a forecast output selector so alert rules can target a single quantile.
- Add Grafana service account token and Grafana URL datasource settings.
- Add an endpoint type for hosted forecast APIs alongside the bundled service.
- Ship a working alert rule and automatic service account provisioning in the Compose demo.

## 0.1.1 — 2026-10-20

- Show P10/P90 bounds and legends with a clearer uncertainty band.
- Add day-to-day variation to the synthetic demo.

## 0.1.0 — 2026-10-20

- Forecast numeric series from an existing Grafana datasource using its own query editor.
- Add outlook presets, historical validation, uncertainty bands and summary statistics.
- Keep metric labels in Grafana and protect inference with a server-side API token.
- Bound and cancel concurrent requests; validate history, coverage and forecast settings.
