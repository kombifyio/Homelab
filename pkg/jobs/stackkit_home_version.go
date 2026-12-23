package jobs

import (
	"context"

	"golang.org/x/mod/semver"
)

// Reasons why a home cannot be taken over at the version it has.
const (
	// HomeVersionTooOld: kombify cannot update this home in place.
	HomeVersionTooOld = "version_too_old"
	// HomeVersionNewer: the home runs a newer StackKits version than kombify
	// offers. kombify never moves a home back.
	HomeVersionNewer = "version_newer"
	// HomeVersionOnHold: the update this home needs is on hold until kombify
	// carries a later StackKits release.
	HomeVersionOnHold = "version_on_hold"
)

// pocketID3MigratingStackKitsRelease is the first release whose upgrade tool
// brings an installation with Pocket ID 2 to Pocket ID 3 with its passkeys. A
// takeover from v0.62.16, the public installer's release, to it ran on a guest
// (platform-cqzjow).
const pocketID3MigratingStackKitsRelease = "v0.69.10"

// HomeTakeoverVersionBlocker says why a home of kit applied by installed cannot
// be brought to target, the version kombify's commands run with on that server.
// Empty means it can. The hold of PocketID3UpgradeHeld is about off-site backup
// of a Cloud server, which a home server does not have.
func HomeTakeoverVersionBlocker(kit, installed, target string) string {
	from, to := stackKitReleaseTag(installed), stackKitReleaseTag(target)
	switch {
	case !semver.IsValid(from), !semver.IsValid(to),
		semver.Compare(from, BootstrapLevelCutoverStackKitsRelease) < 0:
		return HomeVersionTooOld
	case semver.Compare(from, to) > 0:
		return HomeVersionNewer
	case !PocketID3UpgradeHeld(from, to):
		return ""
	case NormalizeStackKitRef(kit) == "basement-kit" && semver.Compare(to, pocketID3MigratingStackKitsRelease) >= 0:
		return ""
	default:
		return HomeVersionOnHold
	}
}

// NodeStackKitsVersion is the StackKits version commands to one server run
// with: the one its Guard has installed while a newer one waits for the
// owner's approval, and the version kombify offers otherwise.
func NodeStackKitsVersion(ctx context.Context, tenantID, agentID, stackID string) (string, error) {
	if node, withheld := ReadNodeStackKitRelease(ctx, tenantID, agentID); withheld {
		return stackKitReleaseTag(node.Installed.Version), nil
	}
	release, err := CachedTargetStackKitReleaseForStack(ctx, tenantID, stackID)
	if err != nil || release == nil {
		return "", err
	}
	return stackKitReleaseTag(release.Receipt().Version), nil
}
