package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	jsoniter "github.com/json-iterator/go"
)

const (
	maxSeries         = 16
	minimumContext    = 64
	minimumFinite     = 48
	defaultGrafanaURL = "http://localhost:3000"
	nameSeparator     = " \u00B7 "
)

var queryDefaults = model{
	HistoryHours:     168,
	StepSeconds:      300,
	PredictionLength: 72,
	Backtest:         true,
	BacktestLength:   72,
	Mode:             "forecast",
	Quantile:         "all",
}

// model is a Timestral query after defaults are merged in (plugin/src/types.ts queryDefaults).
type model struct {
	RefID               string
	SourceDatasourceUID string
	SourceQuery         json.RawMessage
	HistoryHours        float64
	StepSeconds         int64
	PredictionLength    int64
	Backtest            bool
	BacktestLength      int64
	Mode                string
	Min                 *float64
	Max                 *float64
	Unit                string
	SeriesLabel         string
	Quantile            string
}

// rawModel keeps absent fields nil so query defaults survive.
type rawModel struct {
	SourceDatasourceUID *string         `json:"sourceDatasourceUid"`
	SourceQuery         json.RawMessage `json:"sourceQuery"`
	HistoryHours        *float64        `json:"historyHours"`
	StepSeconds         *int64          `json:"stepSeconds"`
	PredictionLength    *int64          `json:"predictionLength"`
	Backtest            *bool           `json:"backtest"`
	BacktestLength      *int64          `json:"backtestLength"`
	Mode                *string         `json:"mode"`
	Min                 *float64        `json:"min"`
	Max                 *float64        `json:"max"`
	Unit                *string         `json:"unit"`
	SeriesLabel         *string         `json:"seriesLabel"`
	Quantile            *string         `json:"quantile"`
}

func mergeModel(q backend.DataQuery) (model, error) {
	m := queryDefaults
	m.RefID = q.RefID
	var raw rawModel
	if len(q.JSON) > 0 {
		if err := json.Unmarshal(q.JSON, &raw); err != nil {
			return m, fmt.Errorf("parse query model: %w", err)
		}
	}
	if raw.SourceDatasourceUID != nil {
		m.SourceDatasourceUID = *raw.SourceDatasourceUID
	}
	if raw.SourceQuery != nil {
		m.SourceQuery = raw.SourceQuery
	}
	if raw.HistoryHours != nil {
		m.HistoryHours = *raw.HistoryHours
	}
	if raw.StepSeconds != nil {
		m.StepSeconds = *raw.StepSeconds
	}
	if raw.PredictionLength != nil {
		m.PredictionLength = *raw.PredictionLength
	}
	if raw.Backtest != nil {
		m.Backtest = *raw.Backtest
	}
	if raw.BacktestLength != nil {
		m.BacktestLength = *raw.BacktestLength
	}
	if raw.Mode != nil {
		m.Mode = *raw.Mode
	}
	if raw.Min != nil {
		m.Min = raw.Min
	}
	if raw.Max != nil {
		m.Max = raw.Max
	}
	if raw.Unit != nil {
		m.Unit = *raw.Unit
	}
	if raw.SeriesLabel != nil {
		m.SeriesLabel = *raw.SeriesLabel
	}
	if raw.Quantile != nil {
		m.Quantile = *raw.Quantile
	}
	return m, nil
}

// resolveWindow aligns the end to the step grid and sizes the history window from it,
// matching plugin/src/datasource.ts queryTarget.
func resolveWindow(nowMs, toMs, step int64, historyHours float64) (start, end int64) {
	end = (min(nowMs, toMs) / 1000 / step) * step
	slots := int64(math.Floor(historyHours * 3600 / float64(step)))
	return end - slots*step, end
}

type TimestralDatasource struct {
	serviceURL     string
	grafanaURL     string
	apiType        string
	apiToken       string
	grafanaSAToken string
	httpClient     *http.Client
}

func NewTimestralDatasource(_ context.Context, settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {
	var jsonData struct {
		ServiceURL string `json:"serviceUrl"`
		GrafanaURL string `json:"grafanaUrl"`
		APIType    string `json:"apiType"`
	}
	if len(settings.JSONData) > 0 {
		if err := json.Unmarshal(settings.JSONData, &jsonData); err != nil {
			return nil, fmt.Errorf("parse datasource settings: %w", err)
		}
	}
	return &TimestralDatasource{
		serviceURL:     strings.TrimSuffix(jsonData.ServiceURL, "/"),
		grafanaURL:     strings.TrimSuffix(jsonData.GrafanaURL, "/"),
		apiType:        jsonData.APIType,
		apiToken:       settings.DecryptedSecureJSONData["apiToken"],
		grafanaSAToken: settings.DecryptedSecureJSONData["grafanaSaToken"],
		httpClient:     &http.Client{},
	}, nil
}

func (d *TimestralDatasource) Dispose() {}

func (d *TimestralDatasource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	res := backend.NewQueryDataResponse()
	for _, q := range req.Queries {
		res.Responses[q.RefID] = d.query(ctx, req, q)
	}
	return res, nil
}

func (d *TimestralDatasource) query(ctx context.Context, req *backend.QueryDataRequest, q backend.DataQuery) backend.DataResponse {
	m, err := mergeModel(q)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	// A step below 1 also divides by zero in the window math.
	if m.StepSeconds < 1 {
		return backend.DataResponse{Error: errors.New("Sample interval must be an integer from 1 to 86,400 seconds.")}
	}
	ownUID := ""
	if req.PluginContext.DataSourceInstanceSettings != nil {
		ownUID = req.PluginContext.DataSourceInstanceSettings.UID
	}
	if err := d.guard(m, ownUID); err != nil {
		return backend.DataResponse{Error: err}
	}
	start, end := resolveWindow(time.Now().UnixMilli(), q.TimeRange.To.UnixMilli(), m.StepSeconds, m.HistoryHours)
	frames, err := d.fetchSourceFrames(ctx, &m, start, end)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	extracted, err := extractSeries(frames, &m, m.StepSeconds, start, end)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	forecast, err := d.forecast(ctx, &m, extracted.series)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	return backend.DataResponse{Frames: resultFrames(forecast, &m, extracted, q.TimeRange.From.UnixMilli())}
}

func (d *TimestralDatasource) guard(m model, ownUID string) error {
	switch {
	case m.SourceDatasourceUID == "":
		return errors.New("Choose a source datasource to forecast.")
	case m.SourceDatasourceUID == ownUID:
		return errors.New("Choose an original metrics datasource; Timestral cannot use itself or another Timestral datasource.")
	case m.SourceDatasourceUID == "-- Mixed --" || m.SourceDatasourceUID == "-- Dashboard --" || strings.HasPrefix(m.SourceDatasourceUID, "__expr__"):
		return errors.New("Choose a datasource that returns numeric time series. Mixed, dashboard and expression datasources are not supported.")
	case d.grafanaSAToken == "":
		return errors.New("Grafana service account token is not configured. Add it in the datasource settings.")
	case d.serviceURL == "":
		return errors.New("Enter the URL of your Timestral inference service. Open the Timestral datasource settings to configure it.")
	}
	return nil
}

func (d *TimestralDatasource) resolveGrafanaURL(ctx context.Context) string {
	if d.grafanaURL != "" {
		return d.grafanaURL
	}
	if cfg := backend.GrafanaConfigFromContext(ctx); cfg != nil {
		if appURL, err := cfg.AppURL(); err == nil && appURL != "" {
			return strings.TrimSuffix(appURL, "/")
		}
	}
	return defaultGrafanaURL
}

func (d *TimestralDatasource) fetchSourceFrames(ctx context.Context, m *model, start, end int64) ([]*data.Frame, error) {
	var source map[string]any
	if len(m.SourceQuery) > 0 {
		// json.Number keeps integers in the source model byte-exact, e.g. nanosecond thresholds.
		dec := json.NewDecoder(bytes.NewReader(m.SourceQuery))
		dec.UseNumber()
		if err := dec.Decode(&source); err != nil {
			return nil, errors.New("The source query model is not a JSON object.")
		}
	}
	if source == nil {
		source = map[string]any{}
	}
	source["refId"] = "source"
	source["datasource"] = map[string]any{"uid": m.SourceDatasourceUID}
	source["intervalMs"] = m.StepSeconds * 1000
	// +1 keeps both window ends in the grid, matching the frontend's request.
	source["maxDataPoints"] = (end-start)/m.StepSeconds + 1
	body, err := json.Marshal(map[string]any{
		"queries": []any{source},
		"from":    strconv.FormatInt(start*1000, 10),
		"to":      strconv.FormatInt(end*1000, 10),
	})
	if err != nil {
		return nil, err
	}
	grafanaURL := d.resolveGrafanaURL(ctx)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, grafanaURL+"/api/ds/query", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+d.grafanaSAToken)
	resp, err := d.httpClient.Do(r)
	if err != nil {
		return nil, fmt.Errorf("Grafana query failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var payload struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &payload)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("Grafana rejected the service account token (HTTP %d). Check the Grafana service account token in the datasource settings.", resp.StatusCode)
		}
		if payload.Message != "" {
			return nil, fmt.Errorf("Source query failed with HTTP %d: %s", resp.StatusCode, payload.Message)
		}
		return nil, fmt.Errorf("Source query failed with HTTP %d.", resp.StatusCode)
	}
	var envelope struct {
		Results map[string]struct {
			Status int               `json:"status"`
			Error  string            `json:"error"`
			Frames []json.RawMessage `json:"frames"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode Grafana query response: %w", err)
	}
	result, ok := envelope.Results["source"]
	if !ok {
		return nil, errors.New("Source query failed: Grafana returned no result for the source query.")
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	if result.Status != http.StatusOK {
		return nil, fmt.Errorf("Source query failed with status %d.", result.Status)
	}
	frames := make([]*data.Frame, 0, len(result.Frames))
	for _, rawFrame := range result.Frames {
		var f data.Frame
		if err := jsoniter.Unmarshal(rawFrame, &f); err != nil {
			return nil, fmt.Errorf("decode source frame: %w", err)
		}
		frames = append(frames, &f)
	}
	return frames, nil
}

type inputSeries struct {
	ID         string     `json:"id"`
	Timestamps []int64    `json:"timestamps"`
	Values     []*float64 `json:"values"`
	Min        *float64   `json:"min,omitempty"`
	Max        *float64   `json:"max,omitempty"`
}

type forecastRequest struct {
	Series           []inputSeries `json:"series"`
	StepSeconds      int64         `json:"step_seconds"`
	PredictionLength int64         `json:"prediction_length"`
	Backtest         bool          `json:"backtest"`
	BacktestLength   int64         `json:"backtest_length"`
}

type forecastSeries struct {
	ID       string `json:"id"`
	Observed struct {
		Timestamps []int64    `json:"timestamps"`
		Values     []*float64 `json:"values"`
	} `json:"observed"`
	Forecast struct {
		Timestamps []int64   `json:"timestamps"`
		P10        []float64 `json:"p10"`
		P50        []float64 `json:"p50"`
		P90        []float64 `json:"p90"`
	} `json:"forecast"`
	Backtest    *forecastBacktest `json:"backtest"`
	Diagnostics map[string]any    `json:"diagnostics"`
}

type forecastBacktest struct {
	Timestamps       []int64    `json:"timestamps"`
	Actual           []*float64 `json:"actual"`
	P10              []float64  `json:"p10"`
	P50              []float64  `json:"p50"`
	P90              []float64  `json:"p90"`
	MAE              *float64   `json:"mae"`
	NaiveMAE         *float64   `json:"naive_mae"`
	IntervalCoverage *float64   `json:"interval_coverage"`
}

type forecastResponse struct {
	Model            string           `json:"model"`
	Revision         string           `json:"revision"`
	GeneratedAt      float64          `json:"generated_at"`
	CacheHit         bool             `json:"cache_hit"`
	InferenceSeconds float64          `json:"inference_seconds"`
	Series           []forecastSeries `json:"series"`
}

// forecast dispatches to the bundled service or the hosted API based on the apiType setting.
func (d *TimestralDatasource) forecast(ctx context.Context, m *model, series []inputSeries) (*forecastResponse, error) {
	if d.apiType == "hosted" {
		return d.forecastHosted(ctx, m, series)
	}
	return d.forecastService(ctx, m, series)
}

func (d *TimestralDatasource) forecastService(ctx context.Context, m *model, series []inputSeries) (*forecastResponse, error) {
	body, err := json.Marshal(forecastRequest{
		Series:           series,
		StepSeconds:      m.StepSeconds,
		PredictionLength: m.PredictionLength,
		Backtest:         m.Backtest,
		BacktestLength:   m.BacktestLength,
	})
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, d.serviceURL+"/forecast", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	// The service token is optional: a deployment without one accepts tokenless requests.
	if d.apiToken != "" {
		r.Header.Set("Authorization", "Bearer "+d.apiToken)
	}
	resp, err := d.httpClient.Do(r)
	if err != nil {
		return nil, fmt.Errorf("Timestral service request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, serviceError(resp.StatusCode, resp.Header.Get("Retry-After"), raw)
	}
	var forecast forecastResponse
	if err := json.Unmarshal(raw, &forecast); err != nil {
		return nil, fmt.Errorf("Invalid response from the Timestral service: %w", err)
	}
	return &forecast, nil
}

func serviceError(status int, retryAfter string, body []byte) error {
	message := fmt.Sprintf("The Timestral service returned HTTP %d.", status)
	var payload struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.Detail != "" {
		message = payload.Detail
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		message = "Access was denied. Check the service API token and your access to the selected source datasource."
	case status == http.StatusServiceUnavailable && retryAfter != "":
		message = fmt.Sprintf("%s (Retry-After: %s)", message, retryAfter)
	}
	return fmt.Errorf("Timestral: %s", message)
}

type historyPoint struct {
	T     int64   `json:"t"`
	Value float64 `json:"value"`
}

type hostedRequest struct {
	Horizon int            `json:"horizon"`
	History []historyPoint `json:"history"`
}

type hostedPoint struct {
	T        int64   `json:"t"`
	Forecast float64 `json:"forecast"`
	Low      float64 `json:"low"`
	High     float64 `json:"high"`
}

// hostedResponse keeps only the fields the plugin reads; p20-p80, upstream and
// covariates are ignored.
type hostedResponse struct {
	Points []hostedPoint `json:"points"`
	Model  string        `json:"model"`
}

func (d *TimestralDatasource) postHosted(ctx context.Context, body []byte) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, d.serviceURL+"/api/v1/timeseries/forecast", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	// The hosted deployment is network-gated; the token header is sent only when configured.
	if d.apiToken != "" {
		r.Header.Set("Authorization", "Bearer "+d.apiToken)
	}
	return d.httpClient.Do(r)
}

// forecastHosted fans out one flat-history request per series and maps the responses
// back into the shared forecastResponse shape so resultFrames is unchanged.
func (d *TimestralDatasource) forecastHosted(ctx context.Context, m *model, series []inputSeries) (*forecastResponse, error) {
	started := time.Now()
	response := &forecastResponse{
		GeneratedAt: float64(started.Unix()),
		Series:      make([]forecastSeries, 0, len(series)),
	}
	for i := range series {
		input := &series[i]
		history := make([]historyPoint, 0, len(input.Timestamps))
		for j, ts := range input.Timestamps {
			if value := input.Values[j]; value != nil {
				history = append(history, historyPoint{T: ts, Value: *value})
			}
		}
		body, err := json.Marshal(hostedRequest{Horizon: int(m.PredictionLength), History: history})
		if err != nil {
			return nil, err
		}
		resp, err := d.postHosted(ctx, body)
		if err != nil {
			return nil, fmt.Errorf("Timestral service request failed: %w", err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, serviceError(resp.StatusCode, resp.Header.Get("Retry-After"), raw)
		}
		var hosted hostedResponse
		if err := json.Unmarshal(raw, &hosted); err != nil {
			return nil, fmt.Errorf("Invalid response from the Timestral service: %w", err)
		}
		// An empty forecast would surface as OK/NoData in Grafana alerting; fail loudly instead.
		if len(hosted.Points) == 0 {
			return nil, errors.New("The hosted API returned an empty forecast for one of the series.")
		}
		if response.Model == "" {
			response.Model = hosted.Model
		}
		out := forecastSeries{ID: input.ID}
		out.Observed.Timestamps = input.Timestamps
		out.Observed.Values = input.Values
		for _, point := range hosted.Points {
			// The hosted API has no min/max support, so quantiles are clamped client-side.
			low, mid, high := point.Low, point.Forecast, point.High
			if m.Min != nil {
				low = math.Max(low, *m.Min)
				mid = math.Max(mid, *m.Min)
				high = math.Max(high, *m.Min)
			}
			if m.Max != nil {
				low = math.Min(low, *m.Max)
				mid = math.Min(mid, *m.Max)
				high = math.Min(high, *m.Max)
			}
			out.Forecast.Timestamps = append(out.Forecast.Timestamps, point.T)
			out.Forecast.P10 = append(out.Forecast.P10, low)
			out.Forecast.P50 = append(out.Forecast.P50, mid)
			out.Forecast.P90 = append(out.Forecast.P90, high)
		}
		response.Series = append(response.Series, out)
	}
	response.InferenceSeconds = time.Since(started).Seconds()
	return response, nil
}

type bucket struct {
	value      *float64
	originalMs int64
}

type extracted struct {
	series       []inputSeries
	units        map[string]string
	names        map[string]string
	sourceLabels map[string]data.Labels
}

// extractSeries ports plugin/src/frames.ts extractSeries: buckets source points onto the
// step grid, keeps the latest finite sample per bucket and builds display names.
func extractSeries(frames []*data.Frame, m *model, step, start, end int64) (*extracted, error) {
	out := &extracted{
		units:        map[string]string{},
		names:        map[string]string{},
		sourceLabels: map[string]data.Labels{},
	}
	used := map[string]bool{}
	for _, frame := range frames {
		if frame == nil {
			continue
		}
		if frame.TimeSeriesSchema().Type == data.TimeSeriesTypeLong {
			wide, err := data.LongToWide(frame, nil)
			if err != nil {
				continue
			}
			frame = wide
		}
		var timeField *data.Field
		var numeric []*data.Field
		for _, field := range frame.Fields {
			switch {
			case field.Type().Time() && timeField == nil:
				timeField = field
			case field.Type().Numeric():
				numeric = append(numeric, field)
			}
		}
		if timeField == nil {
			continue
		}
		for _, field := range numeric {
			name := displayName(frame, field, len(numeric), m, used)
			buckets := map[int64]*bucket{}
			for i := 0; i < timeField.Len(); i++ {
				ms, ok := timeMillis(timeField, i)
				if !ok {
					continue
				}
				originalSec := ms / 1000
				ts := originalSec / step * step
				if originalSec < start || originalSec > end || ts < start || ts > end {
					continue
				}
				value, _ := field.FloatAt(i)
				if math.IsNaN(value) {
					if _, seen := buckets[ts]; !seen {
						buckets[ts] = &bucket{originalMs: ms}
					}
					continue
				}
				if math.Abs(value) > 1e30 {
					return nil, errors.New("Source values must have an absolute value no greater than 1e30.")
				}
				if previous, seen := buckets[ts]; !seen || previous.value == nil || ms >= previous.originalMs {
					v := value
					buckets[ts] = &bucket{value: &v, originalMs: ms}
				}
			}
			if len(buckets) == 0 {
				continue
			}
			timestamps := make([]int64, (end-start)/step+1)
			for i := range timestamps {
				timestamps[i] = start + int64(i)*step
			}
			observations := make([]*float64, len(timestamps))
			for i, ts := range timestamps {
				if b, ok := buckets[ts]; ok {
					observations[i] = b.value
				}
			}
			if err := checkSeries(name, observations, m); err != nil {
				return nil, err
			}
			id := fmt.Sprintf("series-%d", len(out.series)+1)
			out.series = append(out.series, inputSeries{
				ID:         id,
				Timestamps: timestamps,
				Values:     observations,
				Min:        m.Min,
				Max:        m.Max,
			})
			unit := m.Unit
			if unit == "" && field.Config != nil {
				unit = field.Config.Unit
			}
			out.units[id] = unit
			out.names[id] = name
			out.sourceLabels[id] = field.Labels
		}
	}
	switch {
	case len(out.series) == 0:
		return nil, errors.New("The source query returned no numeric time series. Use a range query with a time field and numeric value fields; logs, traces, instant queries and string-only tables cannot be forecast.")
	case len(out.series) > maxSeries:
		return nil, fmt.Errorf("The source query returned %d series; the Timestral service accepts at most %d.", len(out.series), maxSeries)
	}
	return out, nil
}

func checkSeries(name string, observations []*float64, m *model) error {
	finite := 0
	for _, value := range observations {
		if value != nil {
			finite++
		}
	}
	if len(observations) < minimumContext || finite < minimumFinite || float64(finite)/float64(len(observations)) < 0.5 {
		return fmt.Errorf("%s: need at least 64 sample slots, 48 finite observations and 50%% coverage. Choose a longer-lived series or adjust the history and sample interval.", name)
	}
	for _, value := range observations[len(observations)-3:] {
		if value != nil {
			if !m.Backtest {
				return nil
			}
			cut := len(observations) - int(m.BacktestLength)
			if cut < 0 {
				cut = 0
			}
			return checkTraining(name, observations[:cut])
		}
	}
	return fmt.Errorf("%s: the last three samples are missing. Check that the source is still reporting, or use a historical range end.", name)
}

func checkTraining(name string, training []*float64) error {
	finite := 0
	for _, value := range training {
		if value != nil {
			finite++
		}
	}
	if len(training) < minimumContext || finite < minimumFinite || float64(finite)/float64(len(training)) < 0.5 {
		return fmt.Errorf("%s: the training history before the holdout needs 64 sample slots, 48 finite observations and 50%% coverage. Add history or shorten the holdout.", name)
	}
	return nil
}

func displayName(frame *data.Frame, field *data.Field, numeric int, m *model, used map[string]bool) string {
	labelPairs := ""
	if len(field.Labels) > 0 {
		keys := make([]string, 0, len(field.Labels))
		for key := range field.Labels {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		pairs := make([]string, 0, len(keys))
		for _, key := range keys {
			pairs = append(pairs, key+"="+field.Labels[key])
		}
		labelPairs = strings.Join(pairs, ", ")
	}
	base := m.SeriesLabel
	if base == "" && field.Config != nil {
		base = field.Config.DisplayNameFromDS
	}
	if base == "" {
		if numeric > 1 {
			base = frame.Name
			if base != "" {
				base += nameSeparator
			}
			base += field.Name
		} else {
			base = frame.Name
			if base == "" {
				base = field.Name
			}
		}
	}
	candidate := base
	if labelPairs != "" {
		candidate += " {" + labelPairs + "}"
	}
	name := candidate
	for suffix := 2; used[name]; suffix++ {
		name = fmt.Sprintf("%s [%d]", candidate, suffix)
	}
	used[name] = true
	return name
}

func timeMillis(field *data.Field, i int) (int64, bool) {
	switch value := field.At(i).(type) {
	case time.Time:
		return value.UnixMilli(), true
	case *time.Time:
		if value == nil {
			return 0, false
		}
		return value.UnixMilli(), true
	default:
		return 0, false
	}
}

// numberField ports the frontend numberField visual config so panels render identically.
func numberField(name string, values any, unit, color string, labels data.Labels) *data.Field {
	custom := map[string]any{"lineWidth": 2}
	lower := strings.HasSuffix(name, "p10")
	upper := strings.HasSuffix(name, "p90")
	if lower || upper {
		custom = map[string]any{
			"lineWidth":   1,
			"lineStyle":   map[string]any{"fill": "dash", "dash": []int{4, 4}},
			"fillOpacity": 0,
			"hideFrom":    map[string]any{"legend": false},
		}
		if upper {
			custom["fillOpacity"] = 24
			custom["fillBelowTo"] = strings.TrimSuffix(name, "p90") + "p10"
		}
	}
	field := data.NewField(name, labels, values)
	config := &data.FieldConfig{Unit: unit, Custom: custom}
	if color != "" {
		config.Color = map[string]any{"mode": "fixed", "fixedColor": color}
	}
	field.Config = config
	return field
}

func frameMeta(f *forecastResponse, series *forecastSeries, visualization data.VisType) *data.FrameMeta {
	return &data.FrameMeta{
		PreferredVisualization: visualization,
		Custom: map[string]any{
			"model":            f.Model,
			"revision":         f.Revision,
			"generatedAt":      f.GeneratedAt,
			"cacheHit":         f.CacheHit,
			"inferenceSeconds": f.InferenceSeconds,
			"diagnostics":      series.Diagnostics,
		},
	}
}

func newFrame(name, refID string, meta *data.FrameMeta, fields ...*data.Field) *data.Frame {
	frame := data.NewFrame(name, fields...)
	frame.RefID = refID
	frame.Meta = meta
	return frame
}

func times(secs []int64) []time.Time {
	out := make([]time.Time, len(secs))
	for i, sec := range secs {
		out[i] = time.Unix(sec, 0).UTC()
	}
	return out
}

func single(value *float64) []*float64 {
	return []*float64{value}
}

// resultFrames ports plugin/src/frames.ts resultFrames. Output numeric fields carry the
// source series labels so Grafana alerting can key instances by them.
func resultFrames(f *forecastResponse, m *model, ex *extracted, visibleFromMs int64) data.Frames {
	var frames data.Frames
	for i := range f.Series {
		series := &f.Series[i]
		unit := m.Unit
		if unit == "" {
			unit = ex.units[series.ID]
		}
		label := ex.names[series.ID]
		if label == "" {
			label = series.ID
		}
		labels := ex.sourceLabels[series.ID]
		if labels == nil {
			labels = data.Labels{}
		}
		prefix := ""
		if len(f.Series) > 1 {
			prefix = label + nameSeparator
		}
		switch m.Mode {
		case "summary":
			meta := frameMeta(f, series, data.VisTypeTable)
			var latest *float64
			for _, value := range series.Observed.Values {
				if value != nil {
					latest = value
				}
			}
			median := series.Forecast.P50
			var endValue, peak, peakP90 *float64
			if len(median) > 0 {
				v := median[len(median)-1]
				endValue = &v
				p := slices.Max(median)
				peak = &p
				p90 := slices.Max(series.Forecast.P90)
				peakP90 = &p90
			}
			var change, changePercent *float64
			if endValue != nil && latest != nil {
				c := *endValue - *latest
				change = &c
				if *latest != 0 {
					cp := 100 * c / math.Abs(*latest)
					changePercent = &cp
				}
			}
			var backtestMAE, naiveMAE, coverage *float64
			if series.Backtest != nil {
				backtestMAE = series.Backtest.MAE
				naiveMAE = series.Backtest.NaiveMAE
				coverage = series.Backtest.IntervalCoverage
			}
			frames = append(frames, newFrame(label, m.RefID, meta,
				numberField(prefix+"Latest actual", single(latest), unit, "", labels),
				numberField(prefix+"Forecast end p50", single(endValue), unit, "", labels),
				numberField(prefix+"Forecast peak p50", single(peak), unit, "", labels),
				numberField(prefix+"Forecast peak p90", single(peakP90), unit, "", labels),
				numberField(prefix+"Predicted change", single(change), unit, "", labels),
				numberField(prefix+"Predicted change %", single(changePercent), "percent", "", labels),
				numberField(prefix+"Backtest MAE", single(backtestMAE), unit, "", labels),
				numberField(prefix+"Naive MAE", single(naiveMAE), unit, "", labels),
				numberField(prefix+"Backtest interval coverage", single(coverage), "percentunit", "", labels),
			))
		case "backtest":
			backtest := series.Backtest
			if backtest == nil {
				continue
			}
			meta := frameMeta(f, series, data.VisTypeGraph)
			frames = append(frames, newFrame(label, m.RefID, meta,
				data.NewField("Time", nil, times(backtest.Timestamps)),
				numberField(prefix+"Actual", backtest.Actual, unit, "#73BF69", labels),
				numberField(prefix+"Backtest p10", backtest.P10, unit, "#5794F2", labels),
				numberField(prefix+"Backtest p50", backtest.P50, unit, "#FF9830", labels),
				numberField(prefix+"Backtest p90", backtest.P90, unit, "#5794F2", labels),
			))
		default:
			meta := frameMeta(f, series, data.VisTypeGraph)
			if quantile := m.Quantile; quantile == "p10" || quantile == "p50" || quantile == "p90" {
				values := series.Forecast.P50
				color := "#FF9830"
				switch quantile {
				case "p10":
					values = series.Forecast.P10
					color = "#5794F2"
				case "p90":
					values = series.Forecast.P90
					color = "#5794F2"
				}
				frames = append(frames, newFrame(label, m.RefID, meta,
					data.NewField("Time", nil, times(series.Forecast.Timestamps)),
					numberField(prefix+"Forecast "+quantile, values, unit, color, labels),
				))
				continue
			}
			var visibleTimes []time.Time
			var visibleValues []*float64
			for i, ts := range series.Observed.Timestamps {
				if ts*1000 >= visibleFromMs {
					visibleTimes = append(visibleTimes, time.Unix(ts, 0).UTC())
					visibleValues = append(visibleValues, series.Observed.Values[i])
				}
			}
			frames = append(frames, newFrame(label, m.RefID, meta,
				data.NewField("Time", nil, visibleTimes),
				numberField(prefix+"Actual", visibleValues, unit, "#73BF69", labels),
			))
			frames = append(frames, newFrame(label, m.RefID, meta,
				data.NewField("Time", nil, times(series.Forecast.Timestamps)),
				numberField(prefix+"Forecast p10", series.Forecast.P10, unit, "#5794F2", labels),
				numberField(prefix+"Forecast p50", series.Forecast.P50, unit, "#FF9830", labels),
				numberField(prefix+"Forecast p90", series.Forecast.P90, unit, "#5794F2", labels),
			))
		}
	}
	return frames
}

func (d *TimestralDatasource) CheckHealth(ctx context.Context, _ *backend.CheckHealthRequest) (*backend.CheckHealthResult, error) {
	if d.serviceURL == "" {
		return healthError("Enter the URL of your Timestral inference service. Open the Timestral datasource settings to configure it."), nil
	}
	var result *backend.CheckHealthResult
	if d.apiType == "hosted" {
		result = d.checkHostedHealth(ctx)
	} else {
		result = d.checkServiceHealth(ctx)
	}
	if result != nil {
		return result, nil
	}
	return d.checkGrafanaToken(ctx), nil
}

// checkServiceHealth probes the bundled service readiness endpoint; nil means healthy.
func (d *TimestralDatasource) checkServiceHealth(ctx context.Context) *backend.CheckHealthResult {
	status, err := d.get(ctx, d.serviceURL+"/health/ready", "")
	if err != nil {
		return healthError(fmt.Sprintf("Cannot connect to the Timestral service at %s: %v. Check that the service is running and the service URL is correct.", d.serviceURL, err))
	}
	if status == http.StatusServiceUnavailable {
		return healthError("The service is reachable, but the model is not ready. Allow the first download to finish, then try again.")
	}
	if status != http.StatusOK {
		return healthError(fmt.Sprintf("The Timestral service returned HTTP %d.", status))
	}
	return nil
}

// checkHostedHealth probes the hosted forecast endpoint with a tiny synthetic request,
// because the hosted API has no health endpoint; nil means healthy.
func (d *TimestralDatasource) checkHostedHealth(ctx context.Context) *backend.CheckHealthResult {
	history := make([]historyPoint, 10)
	for i := range history {
		history[i] = historyPoint{T: 1760000000 + int64(i)*300, Value: float64(41 + i)}
	}
	body, err := json.Marshal(hostedRequest{Horizon: 1, History: history})
	if err != nil {
		return healthError(err.Error())
	}
	resp, err := d.postHosted(ctx, body)
	if err != nil {
		return healthError(fmt.Sprintf("Cannot connect to the Timestral hosted API at %s: %v. Check the service URL in the datasource settings.", d.serviceURL, err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return healthError(fmt.Sprintf("Reading the Timestral hosted API response failed: %v", err))
	}
	if resp.StatusCode != http.StatusOK {
		var payload struct {
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(raw, &payload)
		if payload.Detail != "" {
			return healthError(fmt.Sprintf("The Timestral hosted API returned HTTP %d: %s", resp.StatusCode, payload.Detail))
		}
		return healthError(fmt.Sprintf("The Timestral hosted API returned HTTP %d.", resp.StatusCode))
	}
	var hosted hostedResponse
	if err := json.Unmarshal(raw, &hosted); err != nil {
		return healthError(fmt.Sprintf("The Timestral hosted API returned an invalid response: %v", err))
	}
	if len(hosted.Points) == 0 {
		return healthError("The Timestral hosted API returned no forecast points.")
	}
	return nil
}

// checkGrafanaToken verifies the Grafana service account token; the final Ok result
// is returned when it is valid.
func (d *TimestralDatasource) checkGrafanaToken(ctx context.Context) *backend.CheckHealthResult {
	if d.grafanaSAToken == "" {
		return healthError("Grafana service account token is not configured. Add it in the datasource settings.")
	}
	grafanaURL := d.resolveGrafanaURL(ctx)
	status, err := d.get(ctx, grafanaURL+"/api/org", "Bearer "+d.grafanaSAToken)
	if err != nil {
		return healthError(fmt.Sprintf("Cannot reach Grafana at %s: %v. Set the Grafana URL in the datasource settings if Grafana is behind a proxy.", grafanaURL, err))
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return healthError(fmt.Sprintf("Grafana rejected the service account token (HTTP %d). Check the token's role and expiry, then update it in the datasource settings.", status))
	}
	if status != http.StatusOK {
		return healthError(fmt.Sprintf("Grafana returned HTTP %d when checking the service account token.", status))
	}
	return &backend.CheckHealthResult{
		Status:  backend.HealthStatusOk,
		Message: "Timestral service is ready and the Grafana service account token is valid.",
	}
}

func (d *TimestralDatasource) get(ctx context.Context, url, authorization string) (int, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	resp, err := d.httpClient.Do(r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func healthError(message string) *backend.CheckHealthResult {
	return &backend.CheckHealthResult{Status: backend.HealthStatusError, Message: message}
}
