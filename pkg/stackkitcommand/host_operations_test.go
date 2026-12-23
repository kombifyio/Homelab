package stackkitcommand

import "testing"

// TestIsManagedContainerLabelClasses pins which containers the Guard treats as
// StackKits-managed. A managed container is never started, stopped or
// restarted through HOST_CONTAINER_ACTION, so a false negative lets a host
// action bypass the managed service actions and a false positive takes an
// owner's own container away from them. The label sets are the ones the
// StackKits renderer and its helpers actually emit.
func TestIsManagedContainerLabelClasses(t *testing.T) {
	cases := []struct {
		name    string
		labels  map[string]string
		managed bool
	}{
		{"rendered catalog workload (modules/jellyfin golden)", map[string]string{
			"com.docker.compose.project": "stackkit-media-main", "com.docker.compose.service": "jellyfin",
			"io.stackkit.health-failure": "blocking", "io.stackkit.lifecycle": "daemon",
			"io.stackkit.route.id": "media-remote-private", "traefik.enable": "true",
		}, true},
		{"rendered one-shot init container (modules/immich golden)", map[string]string{
			"com.docker.compose.project": "stackkit-photos-main", "io.stackkit.lifecycle": "one-shot",
		}, true},
		{"stacked own application", map[string]string{
			"com.docker.compose.project": "stackkit-own-notes-main", "io.stackkit.health-failure": "blocking",
			"io.stackkit.lifecycle": "daemon", "io.stackkit.own-egress": "v1",
		}, true},
		{"core service with only the remote listener label", map[string]string{
			"com.docker.compose.project": "stackkit-basement-core", "io.stackkit.remote-listener": "true",
		}, true},
		{"Coolify-provider workload (Compose project is Coolify's id)", map[string]string{
			"com.docker.compose.project": "x4k2m9q7c1v8b3n6", "io.stackkit.coolify-recipe-digest": "sha256:00",
			"io.stackkit.lifecycle": "daemon",
		}, true},
		{"restore helper", map[string]string{"io.stackkit.restore.operation": "op-1", "io.stackkit.restore.plan": "sha256:00"}, true},
		{"adoption helper", map[string]string{"io.stackkit.own-adoption": "copy"}, true},
		{"label key in upper case", map[string]string{"IO.STACKKIT.LIFECYCLE": "daemon"}, true},
		{"legacy layer label", map[string]string{"stackkit.layer": "3-application"}, true},
		{"native host owner label", map[string]string{"stackkit.owner.workload": "marketplace"}, true},
		{"legacy kombify label", map[string]string{"com.kombify.stackkits.module": "x"}, true},
		{"legacy managed-by", map[string]string{"managed-by": " Kombistack "}, true},

		{"owner's own compose container", map[string]string{
			"com.docker.compose.project": "media", "com.docker.compose.service": "plex", "traefik.enable": "true",
		}, false},
		{"container without labels", nil, false},
		{"similar but foreign prefix io.stackkits", map[string]string{"io.stackkits.lifecycle": "daemon"}, false},
		{"similar but foreign prefix iostackkit", map[string]string{"iostackkit.lifecycle": "daemon"}, false},
		{"label value naming StackKits is not a key", map[string]string{"org.opencontainers.image.vendor": "io.stackkit.vendor"}, false},
		{"managed-by of another tool", map[string]string{"managed-by": "coolify"}, false},
	}
	for _, tc := range cases {
		if got := IsManagedContainer(tc.labels); got != tc.managed {
			t.Errorf("%s: IsManagedContainer = %v, want %v", tc.name, got, tc.managed)
		}
	}
}
