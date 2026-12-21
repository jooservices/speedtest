//go:build integration

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

type ingestionMetrics struct {
	waits, waitSeconds, geoCalls float64
}

// The endpoint also queries PostgreSQL. These are center-wide deltas including
// background workers and scrape activity, not waits attributable to a single POST.
func logIngestionMetrics(t *testing.T, ctx context.Context, client *http.Client, base string, before ingestionMetrics, beforeErr error) {
	t.Helper()
	after, afterErr := readIngestionMetrics(ctx, client, base)
	if beforeErr != nil || afterErr != nil {
		t.Logf("ingest process metrics unavailable: before=%v after=%v", beforeErr, afterErr)
		if !t.Failed() {
			t.Fail()
		}
		return
	}
	waits, seconds, calls := after.waits-before.waits, after.waitSeconds-before.waitSeconds, after.geoCalls-before.geoCalls
	t.Logf("ingest process deltas: pool_wait_count=%.0f pool_wait_seconds=%.6f geo_calls=%.0f", waits, seconds, calls)
	if calls != 0 {
		t.Error("warm address fixture must make zero online geolocation attempts")
	}
	if waits < 0 || seconds < 0 {
		t.Error("ingestion process counters decreased")
	}
}

func readIngestionMetrics(ctx context.Context, client *http.Client, base string) (ingestionMetrics, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/metrics", nil)
	if err != nil {
		return ingestionMetrics{}, err
	}
	res, err := client.Do(req)
	if err != nil {
		return ingestionMetrics{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return ingestionMetrics{}, fmt.Errorf("metrics HTTP %d", res.StatusCode)
	}
	return parseIngestionMetrics(res.Body)
}

func parseIngestionMetrics(body io.Reader) (ingestionMetrics, error) {
	parser := expfmt.NewTextParser(model.LegacyValidation)
	limited := &io.LimitedReader{R: body, N: 1 << 20}
	families, err := parser.TextToMetricFamilies(limited)
	if err != nil || limited.N == 0 {
		return ingestionMetrics{}, errors.New("invalid or oversized metrics response")
	}
	var sample ingestionMetrics
	for _, field := range []struct {
		name  string
		total *float64
	}{
		{"speedtest_db_pool_wait_count_total", &sample.waits},
		{"speedtest_db_pool_wait_duration_seconds_total", &sample.waitSeconds},
		{"speedtest_geo_lookups_total", &sample.geoCalls},
	} {
		*field.total, err = sumIngestionCounter(families[field.name])
		if err != nil {
			return ingestionMetrics{}, fmt.Errorf("%s: %w", field.name, err)
		}
	}
	return sample, nil
}

func sumIngestionCounter(family *dto.MetricFamily) (float64, error) {
	series := family.GetMetric()
	if len(series) == 0 {
		return 0, errors.New("missing counter")
	}
	var total float64
	for _, m := range series {
		c := m.GetCounter()
		if c == nil || c.Value == nil || c.GetValue() < 0 {
			return 0, errors.New("invalid counter")
		}
		total += c.GetValue()
	}
	if math.IsNaN(total) || math.IsInf(total, 0) {
		return 0, errors.New("nonfinite counter")
	}
	return total, nil
}
