package telemetry_test

import (
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/chadit/CairnOS/internal/scheduler"
)

// TestQueueMetricsRecorded drives the work-queue recorder methods through the
// manual reader and asserts each lands on the right Prometheus series, so the
// scheduler-queue dashboard panels have data behind them.
func TestQueueMetricsRecorded(t *testing.T) {
	t.Parallel()

	rec, reader, _ := newTestRecorder(t)
	ctx := t.Context()

	rec.QueueItemRun(ctx, true)
	rec.QueueItemRun(ctx, false)
	rec.QueueDeadLettered(ctx)
	rec.QueueHeld(ctx)
	rec.QueueResumed(ctx)
	rec.QueueLeaseReclaimed(ctx, 2)
	rec.QueueDepth(ctx, scheduler.QueueStats{Ready: 3, Leased: 1, Dead: 2, OldestReadyAge: 5 * time.Second})

	data := collect(t, reader)

	if got := sumIntFiltered(t, &data, "cairnos_queue_runs_total", attribute.String("outcome", "ok")); got != 1 {
		t.Errorf("ok runs = %d, want 1", got)
	}

	if got := sumIntFiltered(t, &data, "cairnos_queue_runs_total", attribute.String("outcome", "failed")); got != 1 {
		t.Errorf("failed runs = %d, want 1", got)
	}

	if got := sumInt(t, &data, "cairnos_queue_dead_lettered_total"); got != 1 {
		t.Errorf("dead-lettered = %d, want 1", got)
	}

	if got := sumInt(t, &data, "cairnos_queue_held_total"); got != 1 {
		t.Errorf("held = %d, want 1", got)
	}

	if got := sumInt(t, &data, "cairnos_queue_resumed_total"); got != 1 {
		t.Errorf("resumed = %d, want 1", got)
	}

	if got := sumInt(t, &data, "cairnos_queue_reclaimed_total"); got != 2 {
		t.Errorf("reclaimed = %d, want 2", got)
	}

	if got := floatGaugeWithAttr(t, &data, "cairnos_queue_depth", attribute.String("state", "ready")); got != 3 {
		t.Errorf("ready depth = %v, want 3", got)
	}

	if got := floatGaugeWithAttr(t, &data, "cairnos_queue_depth", attribute.String("state", "dead")); got != 2 {
		t.Errorf("dead depth = %v, want 2", got)
	}

	if got := floatGaugeWithAttr(t, &data, "cairnos_queue_oldest_age_seconds", attribute.KeyValue{}); got != 5 {
		t.Errorf("oldest ready age = %v, want 5", got)
	}
}

// floatGaugeWithAttr reads one datapoint off a float64 gauge, optionally
// filtered to the point carrying the match attribute. A match with an empty key
// returns the first point.
func floatGaugeWithAttr(t *testing.T, data *metricdata.ResourceMetrics, name string, match attribute.KeyValue) float64 {
	t.Helper()

	item, found := findMetric(data, name)
	if !found {
		t.Fatalf("metric %s was never observed", name)
	}

	gauge, isGauge := item.Data.(metricdata.Gauge[float64])
	if !isGauge {
		t.Fatalf("metric %s is %T, want Gauge[float64]", name, item.Data)
	}

	for _, point := range gauge.DataPoints {
		if match.Key == "" {
			return point.Value
		}

		attr, present := point.Attributes.Value(match.Key)
		if present && attr.Type() == match.Value.Type() && attr.String() == match.Value.String() {
			return point.Value
		}
	}

	t.Fatalf("gauge %s has no datapoint with %s=%s", name, match.Key, match.Value.AsString())

	return 0
}
