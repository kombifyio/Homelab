package monitoring

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
)

type evaluatedSample struct {
	key    AlertStateKey
	value  float64
	labels map[string]string
}

func (e *AlertEngine) runningContainers(ctx context.Context, rule AlertRule, now time.Time) (map[AlertStateKey]bool, error) {
	running := make(map[AlertStateKey]bool)
	result, err := e.backend.InstantQuery(ctx, "container_running == 1", now)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("container recovery query returned no result")
	}
	if _, ok := result.Value.(promql.Vector); !ok {
		return nil, fmt.Errorf("container recovery query requires a vector")
	}
	for _, sample := range extractFiringSamples(rule, result) {
		if sample.value == 1 {
			running[sample.key] = true
		}
	}
	return running, nil
}

func extractFiringSamples(rule AlertRule, result *QueryResult) []evaluatedSample {
	if result == nil || result.Value == nil {
		return nil
	}
	scope := func(values map[string]string) AlertStateKey {
		return AlertStateKey{
			TenantID: firstLabelValue(values, "tenant_id", "organization_id"),
			ServerID: firstLabelValue(values, "server_id", "runtime_server_id", "agent_id", "worker_id", "node_id", "hostname", "host", "instance"),
			RuleName: rule.Name, ContainerName: ContainerAlertName(rule.Name, values),
		}
	}
	if vec, ok := result.Value.(promql.Vector); ok {
		if len(vec) == 0 {
			return nil
		}
		byKey := make(map[AlertStateKey]evaluatedSample, len(vec))
		order := make([]AlertStateKey, 0, len(vec))
		for _, sample := range vec {
			merged := mergeSampleLabels(rule.Labels, sample.Metric)
			if rule.Name == containerDownRule {
				// A static label must never replace a measured identity.
				delete(merged, "container_name")
				if name := sample.Metric.Get("container_name"); measuredContainerName.MatchString(name) {
					merged["container_name"] = name
				}
			}
			dedupeKey := scope(merged)
			if _, exists := byKey[dedupeKey]; !exists {
				order = append(order, dedupeKey)
			}
			byKey[dedupeKey] = evaluatedSample{
				key:    dedupeKey,
				value:  sample.F,
				labels: merged,
			}
		}
		out := make([]evaluatedSample, 0, len(order))
		for _, key := range order {
			out = append(out, byKey[key])
		}
		return out
	}

	if !isResultFiring(result) {
		return nil
	}
	merged := cloneLabels(rule.Labels)
	if rule.Name == containerDownRule {
		delete(merged, "container_name")
	}
	return []evaluatedSample{{
		key:    scope(merged),
		value:  extractValue(result),
		labels: merged,
	}}
}

func mergeSampleLabels(ruleLabels map[string]string, metric labels.Labels) map[string]string {
	merged := make(map[string]string, len(ruleLabels)+4)
	for key, value := range ruleLabels {
		merged[key] = value
	}
	metric.Range(func(label labels.Label) {
		if label.Name == model.MetricNameLabel {
			return
		}
		if _, exists := merged[label.Name]; !exists {
			merged[label.Name] = label.Value
		}
	})
	return merged
}

func firstLabelValue(m map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(m[key]); value != "" {
			return value
		}
	}
	return ""
}

// isResultFiring checks if a PromQL result indicates an active condition.
// A result is firing if it returns any non-empty vector.
func isResultFiring(result *QueryResult) bool {
	if result == nil || result.Value == nil {
		return false
	}
	str := result.Value.String()
	// Empty vector = no match = not firing
	return str != "" && !strings.Contains(str, "=> 0 @") && str != "{}"
}

// extractValue gets the first numeric value from a PromQL result.
func extractValue(result *QueryResult) float64 {
	if result == nil || result.Value == nil {
		return 0
	}

	// Try to extract from Vector type
	if vec, ok := result.Value.(promql.Vector); ok && len(vec) > 0 {
		return vec[0].F
	}

	return 0
}
