package routes

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/apisurface"
	"github.com/kombifyio/homelab/internal/gocommon/apisurface/mcpbind"
	"github.com/kombifyio/homelab/internal/gocommon/mcporiginauth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kombifyio/homelab/pkg/httpx"
)

// inventoryMCPForwardedHeaders are the request-scoped, non-credential headers
// a route handler may read from the verified MCP request. Authorization,
// cookies and edge signatures are never copied: the verified identity,
// signed entitlements and step-up evidence travel in the request context.
var inventoryMCPForwardedHeaders = []string{
	"X-Request-ID",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Real-IP",
	"User-Agent",
}

// inventoryMCPRouteTool serves one contract operation by invoking its
// registered route handler directly with the verified MCP request context.
// The edge signature is bound to the MCP request's method and path, so the
// synthetic request never passes through the router or its middleware.
func inventoryMCPRouteTool(op *apisurface.Operation, envelope string, routes inventoryMCPRouteLookup) mcpbind.Handler {
	return func(ctx context.Context, _ *mcpsdk.CallToolRequest, arguments map[string]any) (any, error) {
		caller, ok := inventoryMCPCallerFromContext(ctx)
		if !ok {
			return nil, inventoryMCPFailure(inventoryMCPAuthenticationRequired())
		}
		var handler httpx.HandlerFunc
		var pattern string
		if routes != nil {
			handler, pattern, _ = routes(op.Method, op.Path)
		}
		if handler == nil {
			return nil, inventoryMCPFailure(&inventoryError{status: http.StatusServiceUnavailable, reasonCode: "operation_unavailable", message: "Operation unavailable"})
		}
		request, err := inventoryMCPRouteRequest(ctx, op, pattern, arguments, caller.event)
		if err != nil {
			return nil, inventoryMCPFailure(inventoryValidationError("invalid_tool_argument", "Invalid tool argument"))
		}
		recorder := httptest.NewRecorder()
		var auth *httpx.Principal
		if caller.event != nil {
			auth = caller.event.Auth
		}
		httpx.Invoke(recorder, request, auth, handler)
		return inventoryMCPRouteResult(op, envelope, recorder.Result())
	}
}

// inventoryMCPRouteRequest builds the route request from the surface
// arguments: path values bound by position to the registered pattern's
// wildcard names, query and header arguments by wire name, and the JSON body.
func inventoryMCPRouteRequest(ctx context.Context, op *apisurface.Operation, pattern string, arguments map[string]any, source *httpx.Event) (*http.Request, error) {
	target, pathValues, err := inventoryMCPRoutePath(op, pattern, arguments)
	if err != nil {
		return nil, err
	}
	query, header, bodyProperties := inventoryMCPRouteArguments(op, arguments)
	if err = inventoryMCPApplyPlacementPin(op, source, query); err != nil {
		return nil, err
	}
	body, err := inventoryMCPRouteBody(op, arguments, bodyProperties, header)
	if err != nil {
		return nil, err
	}
	if encoded := query.Encode(); encoded != "" {
		target += "?" + encoded
	}
	request, err := http.NewRequestWithContext(ctx, op.Method, target, body)
	if err != nil {
		return nil, err
	}
	for name, value := range pathValues {
		request.SetPathValue(name, value)
	}
	setInventoryMCPRouteHeaders(request, source, header)
	if op.Mutating || (op.Method != http.MethodGet && op.Method != http.MethodHead) {
		key, keyErr := inventoryMCPRouteIdempotencyKey(ctx, op, source)
		if keyErr != nil {
			return nil, keyErr
		}
		request.Header.Set("Idempotency-Key", key)
	}
	return request, nil
}

func inventoryMCPWireName(argument apisurface.Argument) string {
	return firstNonEmptyString(argument.WireName, argument.Name)
}

func inventoryMCPRoutePath(op *apisurface.Operation, pattern string, arguments map[string]any) (string, map[string]string, error) {
	templateSegments := strings.Split(op.Path, "/")
	patternSegments := strings.Split(pattern, "/")
	if len(templateSegments) != len(patternSegments) {
		return "", nil, fmt.Errorf("route pattern %q does not match %q", pattern, op.Path)
	}
	pathValues := map[string]string{}
	pathSegments := make([]string, len(templateSegments))
	for i, segment := range templateSegments {
		if !strings.HasPrefix(segment, "{") {
			pathSegments[i] = segment
			continue
		}
		name := strings.Trim(segment, "{}")
		var value string
		for _, argument := range op.Arguments {
			if argument.In == apisurface.InPath && inventoryMCPWireName(argument) == name {
				value = inventoryMCPArgumentString(arguments[argument.Name])
			}
		}
		if value == "" {
			return "", nil, fmt.Errorf("path argument %s missing", name)
		}
		pathSegments[i] = url.PathEscape(value)
		pathValues[strings.TrimSuffix(strings.Trim(patternSegments[i], "{}"), "...")] = value
	}
	return strings.Join(pathSegments, "/"), pathValues, nil
}

func inventoryMCPRouteArguments(op *apisurface.Operation, arguments map[string]any) (url.Values, http.Header, map[string]any) {
	query := url.Values{}
	header := http.Header{}
	bodyProperties := map[string]any{}
	for _, argument := range op.Arguments {
		value, present := arguments[argument.Name]
		if !present {
			continue
		}
		name := inventoryMCPWireName(argument)
		switch argument.In {
		case apisurface.InQuery:
			if items, ok := value.([]any); ok {
				for _, item := range items {
					query.Add(name, inventoryMCPArgumentString(item))
				}
				continue
			}
			query.Set(name, inventoryMCPArgumentString(value))
		case apisurface.InHeader:
			header.Set(name, inventoryMCPArgumentString(value))
		case apisurface.InBody:
			bodyProperties[name] = value
		}
	}
	return query, header, bodyProperties
}

func inventoryMCPApplyPlacementPin(op *apisurface.Operation, source *httpx.Event, query url.Values) error {
	if source == nil || source.Request == nil {
		return nil
	}
	switch source.Request.URL.Path {
	case inventoryMCPServerBoundServicePath:
		expected := source.Request.URL.Query().Get("expected_server_id")
		if !inventoryMCPServerBoundOperations[op.OperationID] || expected == "" {
			return fmt.Errorf("managed service placement pin is required")
		}
		query.Set("expected_server_id", expected)
	case inventoryMCPApprovedUnlockPath:
		if op.OperationID != inventoryMCPServiceActionOperation {
			return fmt.Errorf("approved unlock requires a managed service action")
		}
		if expected := source.Request.URL.Query().Get("expected_server_id"); expected != "" {
			query.Set("expected_server_id", expected)
		}
	}
	return nil
}

func inventoryMCPRouteBody(op *apisurface.Operation, arguments, bodyProperties map[string]any, header http.Header) (io.Reader, error) {
	if op.Body == nil {
		return http.NoBody, nil
	}
	var payload any
	switch op.Body.Mode {
	case apisurface.BodyProperties:
		payload = bodyProperties
	case apisurface.BodyJSON:
		payload = arguments["body"]
	default:
		return nil, fmt.Errorf("body mode %q is not served over MCP", op.Body.Mode)
	}
	if payload == nil {
		return http.NoBody, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	header.Set("Content-Type", firstNonEmptyString(op.Body.ContentType, "application/json"))
	return bytes.NewReader(raw), nil
}

func setInventoryMCPRouteHeaders(request *http.Request, source *httpx.Event, header http.Header) {
	if source != nil && source.Request != nil {
		for _, name := range inventoryMCPForwardedHeaders {
			if value := source.Request.Header.Get(name); value != "" {
				request.Header.Set(name, value)
			}
		}
		request.Host = source.Request.Host
		request.RemoteAddr = source.Request.RemoteAddr
	}
	for name, values := range header {
		request.Header[name] = values
	}
	request.Header.Set("Accept", "application/json")
}

func inventoryMCPRouteIdempotencyKey(ctx context.Context, op *apisurface.Operation, source *httpx.Event) (string, error) {
	if principal, verified := mcporiginauth.FromContext(ctx); verified && op.OperationID == maintenanceOperationID && len(principal.DelegatedAuthority) != 0 {
		return maintenanceSignedIdempotency(principal)
	}
	return inventoryMCPIdempotencyKey(source), nil
}

// inventoryMCPIdempotencyKey reuses the caller's key for its single stateless
// tool call and otherwise mints a fresh one, as the generated CLI does.
func inventoryMCPIdempotencyKey(source *httpx.Event) string {
	if source != nil && source.Request != nil {
		if key := strings.TrimSpace(source.Request.Header.Get("Idempotency-Key")); key != "" {
			return key
		}
	}
	var random [16]byte
	_, _ = rand.Read(random[:])
	return "mcp-" + hex.EncodeToString(random[:])
}

func inventoryMCPArgumentString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		raw, _ := json.Marshal(typed)
		return string(raw)
	}
}

// inventoryMCPRouteResult unwraps the success envelope into the tool result
// and turns a non-2xx answer into a tool error carrying the product's
// structured error body.
func inventoryMCPRouteResult(op *apisurface.Operation, envelope string, response *http.Response) (any, error) {
	body, _ := io.ReadAll(response.Body)
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	var decoded any
	isJSON := strings.HasSuffix(mediaType, "json") && len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &decoded) == nil
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, inventoryMCPRouteFailure(response.StatusCode, decoded, body)
	}
	if !isJSON {
		if len(bytes.TrimSpace(body)) == 0 {
			return map[string]any{inventoryMCPStatusField: response.StatusCode}, nil
		}
		return map[string]any{"content_type": response.Header.Get("Content-Type"), "body": string(body)}, nil
	}
	if op.Output != nil {
		envelope = op.Output.Envelope
	}
	if object, ok := decoded.(map[string]any); ok && envelope != "" {
		if payload, ok := object[envelope]; ok {
			return payload, nil
		}
	}
	return decoded, nil
}

func inventoryMCPRouteFailure(status int, decoded any, body []byte) error {
	detail := map[string]any{}
	switch typed := decoded.(type) {
	case map[string]any:
		if productError, ok := typed[inventoryMCPErrorField].(map[string]any); ok {
			detail = productError
		} else {
			detail = typed
		}
	case nil:
		if text := strings.TrimSpace(string(body)); text != "" {
			detail[routeMessageField] = text
		}
	default:
		detail["body"] = typed
	}
	detail[inventoryMCPStatusField] = status
	if _, ok := detail[inventoryReasonCodeField]; !ok {
		if details, ok := detail["details"].(map[string]any); ok {
			if reason, ok := details[inventoryReasonCodeField].(string); ok && reason != "" {
				detail[inventoryReasonCodeField] = reason
			}
		}
	}
	message, _ := detail[routeMessageField].(string)
	if strings.TrimSpace(message) == "" {
		message = http.StatusText(status)
	}
	return &inventoryMCPToolFailure{message: message, payload: map[string]any{inventoryMCPErrorField: detail}}
}
