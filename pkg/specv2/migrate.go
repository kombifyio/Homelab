package specv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

const maxMigrationDocumentBytes = 1 << 20

// SpecMigrator is the governed StackSpec migration boundary for stored v2
// specs (bootstrap level and admin-console privilege). Implementations must
// return a canonical spec only after the pinned StackKits authority has
// migrated and validated it.
type SpecMigrator interface {
	MigrateBootstrapLevel(ctx context.Context, stored map[string]any) (*BootstrapLevelMigrationResult, error)
	MigrateAdminConsolePolicies(ctx context.Context, stored map[string]any) (*AdminConsolePolicyMigrationResult, error)
}

func writeMigrationDocument(path string, value map[string]any) error {
	if len(value) == 0 {
		return fmt.Errorf("migration document is empty")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxMigrationDocumentBytes {
		return fmt.Errorf("migration document exceeds the bounded input contract")
	}
	return os.WriteFile(path, data, 0o600)
}

func readBoundedMigrationFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > maxMigrationDocumentBytes {
		return nil, fmt.Errorf("migration output must be a bounded regular non-symlink file")
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is fixed beneath the private migration workspace.
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != info.Size() {
		return nil, fmt.Errorf("migration output changed while it was read")
	}
	return data, nil
}

func decodeMigrationSpec(data []byte) (map[string]any, error) {
	var spec map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&spec); err != nil {
		return nil, err
	}
	if err := requireJSONEOF(decoder); err != nil {
		return nil, err
	}
	if len(spec) == 0 {
		return nil, fmt.Errorf("canonical spec is empty")
	}
	return spec, nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("JSON contains trailing values")
		}
		return err
	}
	return nil
}

var _ SpecMigrator = (*CLIValidator)(nil)
