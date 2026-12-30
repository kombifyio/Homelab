package jobs

import (
	"context"
	"errors"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The folder the media applications of a homelab read from is
// storage.mediaRoot of its StackSpec. These stack config keys sit beside the
// StackSpec: the change that was last dispatched, and the folder that was in
// use before a drive took over.
const (
	MediaFolderChangeConfigKey   = "media_folder_change"
	MediaFolderPreviousConfigKey = "media_folder_previous"

	MediaFolderApplying = "applying"
	MediaFolderFailed   = "failed"
)

// FollowMediaFolder brings the keys beside the StackSpec in line with a media
// folder that changes from current to target. The last dispatched change says
// nothing about the new folder; the caller records its own.
func FollowMediaFolder(config map[string]any, current, target string) {
	delete(config, MediaFolderChangeConfigKey)
	switch {
	case !stackkitcommand.ValidDriveMediaFolder(target):
		delete(config, MediaFolderPreviousConfigKey)
	case !stackkitcommand.ValidDriveMediaFolder(current):
		config[MediaFolderPreviousConfigKey] = current
	}
}

// MediaFolderJobs reads the jobs of a media folder change.
type MediaFolderJobs interface {
	GetJob(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
}

// StackMediaFolder is storage.mediaRoot of the stored StackSpec, or "".
func StackMediaFolder(config map[string]any) string {
	spec, _ := config[payloadKeyStackSpecV2].(map[string]any)
	storage, _ := spec["storage"].(map[string]any)
	folder, _ := storage["mediaRoot"].(string)
	return folder
}

// MediaFolderChangeState reports whether the last change of the media folder
// is still applying, failed, or neither. A change whose job was never queued
// counts as failed, so it can be asked for again.
func MediaFolderChangeState(ctx context.Context, store MediaFolderJobs, tenantID string, config map[string]any) (string, error) {
	change, _ := config[MediaFolderChangeConfigKey].(map[string]any)
	var ids []string
	switch value := change["job_ids"].(type) {
	case []string:
		ids = value
	case []any:
		for _, item := range value {
			if id, ok := item.(string); ok {
				ids = append(ids, id)
			}
		}
	}
	state := ""
	for _, id := range ids {
		job, err := store.GetJob(ctx, tenantID, id)
		if errors.Is(err, controlplane.ErrNotFound) {
			state = MediaFolderFailed
			continue
		}
		if err != nil {
			return "", err
		}
		switch JobState(job.State) {
		case JobStateCompleted:
		case JobStatePending, JobStateRunning, JobStateWaiting:
			return MediaFolderApplying, nil
		default:
			state = MediaFolderFailed
		}
	}
	return state, nil
}
