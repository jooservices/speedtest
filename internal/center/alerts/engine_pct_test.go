package alerts

import (
	"testing"

	"github.com/jooservices/speedtest/internal/center/agentapi"
)

func pctResult(down, up float64) agentapi.Result {
	return agentapi.Result{Status: "ok", Down: &down, Up: &up}
}

func TestMetricObservationPercentAtExactFloor(t *testing.T) {
	for n := 1; n <= 100; n++ {
		r := pctResult(float64(5*n), float64(5*n))
		for _, m := range []string{"down_pct", "up_pct"} {
			if hit, obs := metricObservation(Rule{Metric: m, Op: "<", Value: float64(n)}, r, 500, 500); !obs || hit {
				t.Fatalf("%s %d%%: strict floor crossed at equality (hit=%v obs=%v)", m, n, hit, obs)
			}
			if hit, _ := metricObservation(Rule{Metric: m, Op: "<=", Value: float64(n)}, r, 500, 500); !hit {
				t.Fatalf("%s %d%%: inclusive floor not crossed at equality", m, n)
			}
		}
	}
}

func TestMetricObservationPercentKeepsPrecision(t *testing.T) {
	for _, m := range []string{"down_pct", "up_pct"} {
		if hit, _ := metricObservation(Rule{Metric: m, Op: "<", Value: 58}, pctResult(289.999, 289.999), 500, 500); !hit {
			t.Fatalf("%s just below 58%% must cross < 58", m)
		}
		if hit, _ := metricObservation(Rule{Metric: m, Op: "<=", Value: 58}, pctResult(290.001, 290.001), 500, 500); hit {
			t.Fatalf("%s just above 58%% must not cross <= 58", m)
		}
		if _, obs := metricObservation(Rule{Metric: m, Op: "<", Value: 58}, agentapi.Result{Status: "ok"}, 500, 500); obs {
			t.Fatalf("%s missing reading must not be observed", m)
		}
		if _, obs := metricObservation(Rule{Metric: m, Op: "<", Value: 58}, pctResult(290, 290), 0, 0); obs {
			t.Fatalf("%s zero expected must not be observed", m)
		}
	}
	ping := 10.0
	if hit, obs := metricObservation(Rule{Metric: "ping", Op: ">", Value: 10}, agentapi.Result{Status: "ok", Ping: &ping}, 500, 500); hit || !obs {
		t.Fatalf("ping at equality changed: hit=%v obs=%v", hit, obs)
	}
}
