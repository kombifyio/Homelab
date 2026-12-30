//nolint:goconst
package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/prometheus/prometheus/promql"
)

func truncateString(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	return value[:max] + "..."
}

func appendUniqueString(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func formatOptionalTime(value *time.Time) string {
	if value == nil || value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func (h stackOperationsRouteHandlers) queryInstantFloat(parent context.Context, query string) (float64, bool) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()

	result, err := h.backend.InstantQuery(ctx, query, time.Now())
	if err != nil {
		return 0, false
	}
	return promQueryFloat(result)
}

func promQueryFloat(result *monitoring.QueryResult) (float64, bool) {
	if result == nil || result.Value == nil {
		return 0, false
	}
	vector, ok := result.Value.(promql.Vector)
	if !ok || len(vector) == 0 {
		return 0, false
	}
	value := vector[0].F
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return math.Round(value*10) / 10, true
}

func metricUnknown(unit string) stackMetricValue {
	return stackMetricValue{Status: "unknown", Unit: unit}
}

func metricKnown(value float64, unit string) stackMetricValue {
	return stackMetricValue{Status: "ok", Value: float64Pointer(value), Unit: unit}
}

func metricFromAnyMaps(unit string, keys []string, maps ...map[string]any) stackMetricValue {
	for _, values := range maps {
		for _, key := range keys {
			if value, ok := float64FromAny(values[key]); ok {
				return metricKnown(value, unit)
			}
		}
	}
	return metricUnknown(unit)
}

func float64FromAny(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case float32:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		parsed, err := v.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func float64Pointer(v float64) *float64 {
	return &v
}

func promLabelValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	return strings.ReplaceAll(value, `"`, `\"`)
}

func stringListFromAny(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case map[string]any:
		out := make([]string, 0, len(v))
		for key := range v {
			out = append(out, key)
		}
		sort.Strings(out)
		return out
	case json.RawMessage:
		var parsed any
		if err := json.Unmarshal(v, &parsed); err == nil {
			return stringListFromAny(parsed)
		}
	case []byte:
		var parsed any
		if err := json.Unmarshal(v, &parsed); err == nil {
			return stringListFromAny(parsed)
		}
	}
	return nil
}

func mapFromJSONAny(value any) (map[string]any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return v, true
	case json.RawMessage:
		return decodeJSONMap(v)
	case []byte:
		return decodeJSONMap(v)
	case string:
		return decodeJSONMap([]byte(v))
	}
	return nil, false
}

func decodeJSONMap(data []byte) (map[string]any, bool) {
	if len(data) == 0 {
		return nil, false
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil || parsed == nil {
		return nil, false
	}
	return parsed, true
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func boolFromAnyMap(primary, fallback map[string]any, key string) bool {
	if value, ok := boolValueFromAny(primary[key]); ok {
		return value
	}
	if value, ok := boolValueFromAny(fallback[key]); ok {
		return value
	}
	return false
}

func boolValueFromAny(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "1", "true", "yes", "y":
			return true, true
		case "0", "false", "no", "n":
			return false, true
		default:
			return false, false
		}
	default:
		return false, false
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
