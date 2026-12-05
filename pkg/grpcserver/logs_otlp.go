package grpcserver

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	collectorlogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type otlpLogsService struct {
	collectorlogspb.UnimplementedLogsServiceServer
	server *Server
}

func newOTLPLogsService(server *Server) *otlpLogsService {
	return &otlpLogsService{server: server}
}

func (s *otlpLogsService) Export(ctx context.Context, req *collectorlogspb.ExportLogsServiceRequest) (*collectorlogspb.ExportLogsServiceResponse, error) {
	if s == nil || s.server == nil {
		return nil, status.Error(codes.Unavailable, "runtime log store not available")
	}
	agentID, tenantID, err := s.server.authorizeOTLPExporter(ctx)
	if err != nil {
		return nil, err
	}
	entries := otlpLogsToRuntimeLogs(req)
	for i := range entries {
		entries[i].AgentID, entries[i].TenantID = agentID, tenantID
		// Identity comes from the enrolled peer. Remove aliases as well so
		// normalization cannot restore exporter-chosen identities in standalone mode.
		delete(entries[i].Fields, "agent_id")
		delete(entries[i].Fields, "agent.id")
		delete(entries[i].Fields, "tenant_id")
		delete(entries[i].Fields, "tenant.id")
	}
	s.server.appendRuntimeLogBatch(entries)
	return &collectorlogspb.ExportLogsServiceResponse{}, nil
}

func otlpLogsToRuntimeLogs(req *collectorlogspb.ExportLogsServiceRequest) []AgentLogEntry {
	if req == nil {
		return nil
	}
	total := 0
	for _, resourceLogs := range req.GetResourceLogs() {
		for _, scopeLogs := range resourceLogs.GetScopeLogs() {
			total += len(scopeLogs.GetLogRecords())
		}
	}
	entries := make([]AgentLogEntry, 0, total)
	now := time.Now().UTC()
	for _, resourceLogs := range req.GetResourceLogs() {
		resourceFields := otlpKeyValuesToFields(resourceLogs.GetResource().GetAttributes())
		for _, scopeLogs := range resourceLogs.GetScopeLogs() {
			scope := scopeLogs.GetScope()
			var scopeAttrs []*commonpb.KeyValue
			hasScopeMeta := false
			if scope != nil {
				scopeAttrs = scope.GetAttributes()
				hasScopeMeta = scope.GetName() != "" || scope.GetVersion() != "" || len(scopeAttrs) > 0
			}
			scopeFields := resourceFields
			if hasScopeMeta {
				scopeFields = cloneRuntimeLogFieldsWithExtra(resourceFields, 2+len(scopeAttrs))
				if scope.GetName() != "" {
					scopeFields["otel.scope.name"] = scope.GetName()
				}
				if scope.GetVersion() != "" {
					scopeFields["otel.scope.version"] = scope.GetVersion()
				}
				mergeOTLPKeyValues(scopeFields, scopeAttrs)
			}
			for _, record := range scopeLogs.GetLogRecords() {
				recAttrs := record.GetAttributes()
				fields := cloneRuntimeLogFieldsWithExtra(scopeFields, len(recAttrs))
				mergeOTLPKeyValues(fields, recAttrs)
				var traceID, spanID string
				if raw := record.GetTraceId(); len(raw) > 0 {
					traceID = hex.EncodeToString(raw)
				}
				if raw := record.GetSpanId(); len(raw) > 0 {
					spanID = hex.EncodeToString(raw)
				}
				entries = append(entries, AgentLogEntry{
					Timestamp:   otlpLogTimestamp(record, now),
					IngestedAt:  now,
					Source:      "otlp-logs",
					Level:       otlpLogSeverity(record),
					Message:     strings.TrimSpace(otlpAnyValueString(record.GetBody())),
					TraceID:     traceID,
					SpanID:      spanID,
					Fields:      fields,
					ServiceName: firstRuntimeLogValue(fields["service.name"], fields["service_name"]),
					AgentID:     firstRuntimeLogValue(fields["agent_id"], fields["agent.id"]),
				})
			}
		}
	}
	return entries
}

func otlpKeyValuesToFields(attrs []*commonpb.KeyValue) map[string]string {
	if len(attrs) == 0 {
		return nil
	}
	fields := make(map[string]string, len(attrs))
	mergeOTLPKeyValues(fields, attrs)
	if len(fields) == 0 {
		return nil
	}
	return fields
}

func mergeOTLPKeyValues(dst map[string]string, attrs []*commonpb.KeyValue) {
	for _, attr := range attrs {
		if attr == nil {
			continue
		}
		key := strings.TrimSpace(attr.GetKey())
		value := strings.TrimSpace(otlpAnyValueString(attr.GetValue()))
		if key == "" || value == "" {
			continue
		}
		dst[key] = value
	}
}

func cloneRuntimeLogFieldsWithExtra(fields map[string]string, extra int) map[string]string {
	size := len(fields) + extra
	if size == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, size)
	for key, value := range fields {
		out[key] = value
	}
	return out
}

func otlpLogTimestamp(record *logspb.LogRecord, fallback time.Time) time.Time {
	if record == nil {
		return fallback
	}
	if ts := record.GetTimeUnixNano(); ts > 0 {
		return otlpTimestamp(ts)
	}
	if observed := record.GetObservedTimeUnixNano(); observed > 0 {
		return otlpTimestamp(observed)
	}
	return fallback
}

func otlpLogSeverity(record *logspb.LogRecord) string {
	if record == nil {
		return "info"
	}
	if severity := strings.TrimSpace(record.GetSeverityText()); severity != "" {
		return severity
	}
	switch n := record.GetSeverityNumber(); {
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_FATAL:
		return "fatal"
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_ERROR:
		return "error"
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_WARN:
		return "warn"
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_INFO:
		return "info"
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG:
		return "debug"
	default:
		return "info"
	}
}
