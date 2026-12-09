package specv2

import "testing"

// Sensitive compiler boundary: the creating person's setup depth becomes the
// new stack's explicit install intent, and a bare install never runs setup.
func TestMaterializeBootstrapLevel(t *testing.T) {
	for _, tc := range []struct {
		name, mode, level, source, want string
	}{
		{"assisted proposal", "bootstrapped", BootstrapLevelIdentity, BootstrapLevelSourceUnifierProposal, BootstrapLevelIdentity},
		{"manual proposal", "bootstrapped", BootstrapLevelClean, BootstrapLevelSourceUnifierProposal, BootstrapLevelClean},
		{"unanswered default", "bootstrapped", BootstrapLevelTailored, BootstrapLevelSourceSystemDefault, BootstrapLevelTailored},
		{"bare clamps tailored", "bare", BootstrapLevelTailored, BootstrapLevelSourceUnifierProposal, BootstrapLevelClean},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := map[string]any{"install": map[string]any{
				"mode": tc.mode, "bootstrapLevel": BootstrapLevelTailored, "bootstrapLevelSource": BootstrapLevelSourceSystemDefault,
			}}
			got, err := MaterializeBootstrapLevel(spec, tc.level, tc.source)
			if err != nil || got != tc.want {
				t.Fatalf("effective level = %q, %v; want %q", got, err, tc.want)
			}
			install := spec["install"].(map[string]any)
			if install["bootstrapLevel"] != tc.want || install["bootstrapLevelSource"] != tc.source || install["mode"] != tc.mode {
				t.Fatalf("install = %v", install)
			}
		})
	}
	for _, bad := range []struct{ level, source string }{
		{"", BootstrapLevelSourceSystemDefault},
		{"automatic", BootstrapLevelSourceUnifierProposal},
		{BootstrapLevelClean, "upgrade_migrated"},
		{BootstrapLevelClean, "wizard"},
	} {
		if _, err := MaterializeBootstrapLevel(map[string]any{}, bad.level, bad.source); err == nil {
			t.Fatalf("admitted %q/%q", bad.level, bad.source)
		}
	}
	if _, err := MaterializeBootstrapLevel(map[string]any{"install": "bare"}, BootstrapLevelClean, BootstrapLevelSourceSystemDefault); err == nil {
		t.Fatal("non-object install admitted")
	}
}
