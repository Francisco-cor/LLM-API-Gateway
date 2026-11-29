package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// TestRequestDurationCoversLongCompletions guards the bucket ceiling: a 30s
// completion must land in a finite bucket instead of immediately in +Inf.
func TestRequestDurationCoversLongCompletions(t *testing.T) {
	const provider = "bucket-test-provider"
	RequestDuration.WithLabelValues("POST", "/v1/chat/completions", provider).Observe(30)

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "gateway_request_duration_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			if !hasLabel(metric, "provider", provider) {
				continue
			}
			hist := metric.GetHistogram()
			if hist == nil {
				t.Fatal("metric is not a histogram")
			}
			var le30 uint64
			for _, bucket := range hist.GetBucket() {
				if bucket.GetUpperBound() == 30 {
					le30 = bucket.GetCumulativeCount()
				}
			}
			if le30 == 0 {
				t.Fatalf("30s observation is not in the 30s bucket (count=%d)", le30)
			}
			return
		}
	}
	t.Fatal("gateway_request_duration_seconds with the test provider not found")
}

func hasLabel(metric *dto.Metric, name, value string) bool {
	for _, pair := range metric.GetLabel() {
		if pair.GetName() == name && pair.GetValue() == value {
			return true
		}
	}
	return false
}
