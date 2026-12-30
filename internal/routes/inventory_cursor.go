package routes

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

const (
	inventoryCursorField = "cursor"
	inventoryLimitField  = "limit"
	// inventoryNameField finds services by a part of their name.
	inventoryNameField = "name"
	inventoryCursorV1  = 1
	maxInventoryCursor = 2048
	maxInventoryName   = 128
)

type inventoryPageOptions struct {
	Limit  int
	Cursor string
	// Name keeps only the services whose name or key contains it. Only
	// listServices reads it, and answers with every match at once.
	Name string
}

type inventoryCursorPayload struct {
	Version     int    `json:"v"`
	Kind        string `json:"kind"`
	Binding     string `json:"binding"`
	FrozenEmpty bool   `json:"frozen_empty,omitempty"`
	WatermarkAt string `json:"watermark_at,omitempty"`
	WatermarkID string `json:"watermark_id,omitempty"`
	AfterAt     string `json:"after_at,omitempty"`
	AfterID     string `json:"after_id,omitempty"`
	// AfterHostUnit is InventoryPageKey.HostUnit of the last service. A cursor
	// from before this field continues with every unit of the operating system
	// again and skips nothing.
	AfterHostUnit bool `json:"after_host_unit,omitempty"`
	// Withheld fingerprints the servers whose services the first page of a
	// service traversal withheld (inventoryWithheldFingerprint); empty when
	// none or for a server traversal.
	Withheld string `json:"withheld,omitempty"`
}

func inventoryPageFromQuery(values map[string][]string) (inventoryPageOptions, error) {
	options := inventoryPageOptions{Limit: controlplane.DefaultInventoryPageSize}
	if raw := strings.TrimSpace(firstQueryValue(values, inventoryLimitField)); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 || limit > controlplane.MaxInventoryPageSize {
			return inventoryPageOptions{}, inventoryValidationError("invalid_page_limit", "Inventory page limit is invalid")
		}
		options.Limit = limit
	}
	options.Cursor = strings.TrimSpace(firstQueryValue(values, inventoryCursorField))
	if len(options.Cursor) > maxInventoryCursor {
		return inventoryPageOptions{}, inventoryValidationError("invalid_cursor", "Inventory cursor is invalid")
	}
	options.Name = strings.TrimSpace(firstQueryValue(values, inventoryNameField))
	if len(options.Name) > maxInventoryName {
		return inventoryPageOptions{}, inventoryValidationError("invalid_name", "Service name is invalid")
	}
	return options, nil
}

func firstQueryValue(values map[string][]string, key string) string {
	if len(values[key]) == 0 {
		return ""
	}
	return values[key][0]
}

func inventoryPageRequest(kind, scopeKey string, options inventoryPageOptions) (controlplane.InventoryPageRequest, error) {
	request := controlplane.InventoryPageRequest{Limit: options.Limit}
	if request.Limit <= 0 {
		request.Limit = controlplane.DefaultInventoryPageSize
	}
	if strings.TrimSpace(options.Cursor) == "" {
		return request, nil
	}
	payload, err := decodeInventoryCursor(kind, scopeKey, options.Cursor)
	if err != nil {
		return controlplane.InventoryPageRequest{}, err
	}
	request.Watermark = payload.Watermark
	request.After = payload.After
	request.FrozenEmpty = payload.FrozenEmpty
	return request, nil
}

type decodedInventoryCursor struct {
	Watermark   controlplane.InventoryPageKey
	After       controlplane.InventoryPageKey
	FrozenEmpty bool
	Withheld    string
}

func decodeInventoryCursor(kind, scopeKey, encoded string) (decodedInventoryCursor, error) {
	if encoded == "" || len(encoded) > maxInventoryCursor {
		return decodedInventoryCursor{}, inventoryValidationError("invalid_cursor", "Inventory cursor is invalid")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return decodedInventoryCursor{}, inventoryValidationError("invalid_cursor", "Inventory cursor is invalid")
	}
	var payload inventoryCursorPayload
	decoderErr := json.Unmarshal(raw, &payload)
	if decoderErr != nil || payload.Version != inventoryCursorV1 || payload.Kind != kind || payload.Binding != inventoryCursorBinding(kind, scopeKey) {
		return decodedInventoryCursor{}, inventoryValidationError("invalid_cursor", "Inventory cursor is invalid")
	}
	watermark, err := inventoryCursorKey(payload.WatermarkAt, payload.WatermarkID)
	if err != nil {
		return decodedInventoryCursor{}, err
	}
	after, err := inventoryCursorKey(payload.AfterAt, payload.AfterID)
	if err != nil || !validInventoryCursorPosition(payload.FrozenEmpty, watermark, after) {
		return decodedInventoryCursor{}, inventoryValidationError("invalid_cursor", "Inventory cursor is invalid")
	}
	after.HostUnit = payload.AfterHostUnit
	return decodedInventoryCursor{Watermark: watermark, After: after, FrozenEmpty: payload.FrozenEmpty, Withheld: payload.Withheld}, nil
}

func validInventoryCursorPosition(frozenEmpty bool, watermark, after controlplane.InventoryPageKey) bool {
	if frozenEmpty {
		return watermark.IsZero() && after.IsZero()
	}
	if watermark.IsZero() {
		return false
	}
	return after.IsZero() || compareInventoryCursorKeys(after, watermark) <= 0
}

func inventoryCursorKey(at, id string) (controlplane.InventoryPageKey, error) {
	at, id = strings.TrimSpace(at), strings.TrimSpace(id)
	if at == "" && id == "" {
		return controlplane.InventoryPageKey{}, nil
	}
	if at == "" || id == "" || len(id) > 256 {
		return controlplane.InventoryPageKey{}, inventoryValidationError("invalid_cursor", "Inventory cursor is invalid")
	}
	parsed, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return controlplane.InventoryPageKey{}, inventoryValidationError("invalid_cursor", "Inventory cursor is invalid")
	}
	return controlplane.InventoryPageKey{CreatedAt: parsed.UTC(), ID: id}, nil
}

func encodeInventoryCursor(kind, scopeKey string, watermark controlplane.InventoryPageKey, after *controlplane.InventoryPageKey, withheld string) string {
	payload := inventoryCursorPayload{Version: inventoryCursorV1, Kind: kind, Binding: inventoryCursorBinding(kind, scopeKey), Withheld: withheld}
	if watermark.IsZero() {
		payload.FrozenEmpty = true
	}
	if !watermark.IsZero() {
		payload.WatermarkAt = watermark.CreatedAt.UTC().Format(time.RFC3339Nano)
		payload.WatermarkID = watermark.ID
	}
	if after != nil && !after.IsZero() {
		payload.AfterAt = after.CreatedAt.UTC().Format(time.RFC3339Nano)
		payload.AfterID = after.ID
		payload.AfterHostUnit = after.HostUnit
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func encodeInventoryNextCursor(kind, scopeKey string, watermark controlplane.InventoryPageKey, after *controlplane.InventoryPageKey, withheld string) string {
	if after == nil || after.IsZero() {
		return ""
	}
	return encodeInventoryCursor(kind, scopeKey, watermark, after, withheld)
}

// inventoryWithheldFingerprint names a set of withheld servers in a cursor
// without listing them: empty for none, else the SHA-256 of the sorted IDs.
// A service traversal whose withheld set changes between pages could skip
// or split a server's services, so a continuation must carry the same one.
func inventoryWithheldFingerprint(serverIDs []string) string {
	if len(serverIDs) == 0 {
		return ""
	}
	sorted := append([]string{}, serverIDs...)
	sort.Strings(sorted)
	digest := sha256.Sum256([]byte(strings.Join(sorted, "\x00")))
	return hex.EncodeToString(digest[:])
}

func inventoryCursorBinding(kind, scopeKey string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(kind) + "\x00" + strings.TrimSpace(scopeKey)))
	return hex.EncodeToString(digest[:])
}

func inventoryCursorScopeKey(scope controlplane.InventoryReadScope, filter string) string {
	targetType, targetID := scope.Target()
	return strings.Join([]string{
		scope.TenantID(), scope.OwnerSubjectID(), targetType, targetID, strings.TrimSpace(filter),
	}, "\x00")
}

func compareInventoryCursorKeys(left, right controlplane.InventoryPageKey) int {
	switch {
	case left.CreatedAt.Before(right.CreatedAt):
		return -1
	case left.CreatedAt.After(right.CreatedAt):
		return 1
	case left.ID < right.ID:
		return -1
	case left.ID > right.ID:
		return 1
	default:
		return 0
	}
}

func inventoryValidationError(reason, message string) *inventoryError {
	return &inventoryError{status: http.StatusBadRequest, reasonCode: reason, message: message}
}
