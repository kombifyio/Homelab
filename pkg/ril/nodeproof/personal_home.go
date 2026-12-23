package nodeproof

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
	"github.com/kombifyio/homelab/pkg/nodehome"
)

const (
	homeApplyResults  = ".stackkit/evidence/apply/results"
	homeApplyReceipts = ".stackkit/evidence/apply/receipts"
	// maxApplyResults bounds how many of the newest results are read.
	maxApplyResults = 256
	// maxActivationWait bounds how long the record waits for open connections.
	maxActivationWait = 30 * time.Second
)

var applyResultFile = regexp.MustCompile(`^[0-9a-f]{64}\.json$`)

var errNoAppliedPlan = errors.New("the home has no completed apply of its current plan")

// PublishPersonalHome records the applied profile of a home that lies in the
// folder of a person who administers this server. StackKits publishes that
// record itself, but only for a folder root alone can change. The privileged
// executor calls this right after a command the control plane signed for proved
// the home through the pinned StackKits CLI, which checks the owner signature of
// the same apply result; the caller has admitted the folder. The record binds
// that evidence, so any later change of the plan or its result ends it.
//
// A home with another data profile than Standard loses the record: it must not
// reach kombify's services.
func PublishPersonalHome(ctx context.Context, workspace string) error {
	return publishPersonalHome(ctx, workspace, authorityDirectory, changeActivation)
}

func publishPersonalHome(ctx context.Context, workspace, authority string, hold func(context.Context) (func(), error)) error {
	if !nodehome.ValidWorkspace(workspace) {
		return errors.New("invalid home folder")
	}
	// Apply invalidates the record under the same lock.
	ctx, cancel := context.WithTimeout(ctx, maxActivationWait)
	defer cancel()
	release, err := hold(ctx)
	if err != nil {
		return err
	}
	defer release()
	records, err := openTrustedDirectory(authority)
	if err != nil {
		return err
	}
	defer records.Close()
	home, err := nodehome.OpenFolder(workspace)
	if err != nil {
		return err
	}
	defer home.Close()

	rawPlan, err := nodehome.ReadFileIn(home, nodehome.ResolvedPlan, nodehome.MaxRecordBytes)
	if err != nil {
		return err
	}
	planHash, standard, err := homeDataProfile(rawPlan)
	if err != nil {
		return err
	}
	if !standard {
		if err := records.Remove(ProfileAuthorityFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	result, err := appliedResult(home, planHash)
	if err != nil {
		return err
	}
	record := profileAuthority{
		Schema: "kombify.ril-applied-profile.v2", Profile: "standard", Workspace: workspace,
		PlanHash: planHash, ResultHash: "sha256:" + result, PersonalHome: true,
	}
	generated := filepath.Dir(nodehome.ResolvedPlan)
	for _, relative := range []string{
		nodehome.ResolvedPlan, filepath.Join(generated, "generation-manifest.json"), filepath.Join(generated, "generation-receipt.json"),
		filepath.Join(homeApplyResults, result+".json"), filepath.Join(homeApplyReceipts, result+".json"),
		".stackkit/custody/owner.json", ".stackkit/custody/owner-key.json",
	} {
		content, err := nodehome.ReadFileIn(home, relative, nodehome.MaxRecordBytes)
		if err != nil {
			return err
		}
		if relative == nodehome.ResolvedPlan && !slices.Equal(content, rawPlan) {
			return errors.New("the plan of the home changed")
		}
		sum := sha256.Sum256(content)
		record.Evidence = append(record.Evidence, profileEvidence{Path: filepath.Join(workspace, relative), Digest: "sha256:" + hex.EncodeToString(sum[:])})
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return privatefs.Replace(records, ProfileAuthorityFile, raw, 0o600)
}

// homeDataProfile reads the plan's identity and whether it runs the Standard
// data profile of a connected home, by the rule StackKits publishes under.
func homeDataProfile(raw []byte) (planHash string, standard bool, err error) {
	var plan struct {
		PlanHash    string  `json:"planHash"`
		DataProfile *string `json:"dataProfile"`
		Locality    *string `json:"loc"`
		Edition     *string `json:"edition"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		return "", false, err
	}
	if !profileDigest.MatchString(plan.PlanHash) {
		return "", false, errNoAppliedPlan
	}
	standard = (plan.DataProfile == nil || *plan.DataProfile == "standard") &&
		(plan.Locality == nil || *plan.Locality == "hosted") &&
		(plan.Edition == nil || slices.Contains([]string{"selfhost-oss", "saas-standalone", "saas-embedded", "preview"}, *plan.Edition))
	return plan.PlanHash, standard, nil
}

// appliedResult finds the last completed apply of the home, which must be of
// exactly this plan: a plan put back without an apply is not what runs. The name
// of a result is the digest of its content.
func appliedResult(home *os.Root, planHash string) (string, error) {
	directory, err := home.Open(homeApplyResults)
	if err != nil {
		return "", err
	}
	entries, err := directory.ReadDir(-1)
	directory.Close()
	if err != nil {
		return "", err
	}
	type candidate struct {
		name     string
		modified time.Time
	}
	var candidates []candidate
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr == nil && info.Mode().IsRegular() && applyResultFile.MatchString(entry.Name()) {
			candidates = append(candidates, candidate{entry.Name(), info.ModTime()})
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return cmp.Or(b.modified.Compare(a.modified), cmp.Compare(a.name, b.name))
	})
	var last struct {
		digest, planHash string
		appliedAt        time.Time
	}
	for _, found := range candidates[:min(len(candidates), maxApplyResults)] {
		content, err := nodehome.ReadFileIn(home, filepath.Join(homeApplyResults, found.name), nodehome.MaxRecordBytes)
		if err != nil {
			return "", err
		}
		var result struct {
			Kind    string `json:"kind"`
			Binding struct {
				PlanHash string `json:"planHash"`
			} `json:"binding"`
			AppliedAt time.Time `json:"appliedAt"`
		}
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		if json.Unmarshal(content, &result) != nil || result.Kind != "VerifiedApplyResult" || digest+".json" != found.name {
			return "", errors.New("an apply result of the home is damaged")
		}
		if result.AppliedAt.After(last.appliedAt) {
			last.digest, last.planHash, last.appliedAt = digest, result.Binding.PlanHash, result.AppliedAt
		}
	}
	if last.digest == "" || last.planHash != planHash {
		return "", errNoAppliedPlan
	}
	return last.digest, nil
}
