// Package generated carries compose.json, the Compose structure of the
// templates catalog.json was generated from. It is a package of its own so
// only a binary that drafts recipes carries it: the Guard agent links
// pkg/appcatalog and never this.
package generated

import _ "embed"

// Compose is read by pkg/apprecipe.
//
//go:embed compose.json
var Compose []byte
