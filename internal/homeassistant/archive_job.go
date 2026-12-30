package homeassistant

import (
	"context"
	"errors"
)

const (
	copyInstallationField = "installation"
	copyGenerationField   = "store_generation"
)

type archiveProvenance struct {
	installation    string
	storeGeneration string
}

// createNativeArchive journals native dispatch and verifies encrypted off-instance bytes.
// It says nothing about external dependencies: a checksum cannot, so every
// caller states separately what it knows about them. The caller bound the store
// before the claim, and the receipt holds every later call to the same one. It
// also read the source's state before; without it the copy proves no values.
func createNativeArchive(ctx context.Context, key string, s NativeBackup, core *Client, source *sourceState, custody OperationCustody, archives ArchiveStore, dependencyRef, approval string, provenance archiveProvenance) (map[string]any, error) {
	// A Supervisor that still starts refuses the backup, and a claimed operation
	// never orders a second one.
	if supervisor, ok := s.(*Supervisor); ok {
		if _, begun, err := custody.Lookup(ctx, key); err != nil {
			return nil, err
		} else if !begun {
			if err = supervisor.ready(ctx); err != nil {
				return nil, err
			}
		}
	}
	fresh, receipt, err := custody.Claim(ctx, key)
	if err != nil {
		return nil, err
	}
	if receipt["complete"] == true {
		archive, err := retainedIn(archives, receipt)
		if err != nil {
			return nil, err
		}
		if err = archives.Verify(ctx, archive); err != nil {
			return nil, err
		}
		if _, err = custody.ReadRecoveryKey(ctx, key); err != nil {
			return nil, err
		}
		return answered(receipt), nil
	}
	if err = sameStore(archives, receipt); err != nil {
		return nil, err
	}
	if !fresh && str(receipt, "archive_target") == "" {
		// The call that claimed this operation has not named its store yet, or
		// ended before. Only that call may, so this one changes nothing.
		return pending(), nil
	}
	if !fresh && str(receipt, "backup_approval") != approval {
		return nil, ErrBackupApprovalChanged
	}
	recordedInstallation := provenance.installation
	recordedGeneration := provenance.storeGeneration
	if !fresh {
		recordedInstallation = str(receipt, copyInstallationField)
		recordedGeneration = str(receipt, copyGenerationField)
		if recordedInstallation != "" && recordedInstallation != provenance.installation {
			return nil, ErrBackupApprovalChanged
		}
		if recordedGeneration != "" && recordedGeneration != provenance.storeGeneration {
			return nil, ErrArchiveStoreChanged
		}
	}
	var password string
	if fresh {
		password, err = custody.RecoveryKey(ctx, key)
	} else {
		password, err = custody.ReadRecoveryKey(ctx, key)
	}
	if err != nil {
		return nil, err
	}
	name := operationName(key)
	slug := str(receipt, "slug")
	job := str(receipt, "job_id")
	target := archives.Target()
	record := receipt[sourceRecordField]
	if fresh {
		if source != nil {
			record = source.seal(sealer(password))
		}
		initial := map[string]any{"archive_target": target, "backup_approval": approval, sourceRecordField: record}
		if recordedInstallation != "" {
			initial[copyInstallationField] = recordedInstallation
		}
		if recordedGeneration != "" {
			initial[copyGenerationField] = recordedGeneration
		}
		// Recorded ahead of the native dispatch: a later call may not move it.
		if err = custody.Save(ctx, key, initial); err != nil {
			return nil, err
		}
		out, submitErr := s.SubmitFullBackup(ctx, name, password)
		if submitErr != nil {
			if errors.Is(submitErr, ErrUnavailable) {
				return pending(), nil
			}
			return nil, submitErr
		}
		receipt = map[string]any{"slug": out.Slug, "job_id": out.JobID, "archive_target": target, "backup_approval": approval, sourceRecordField: record}
		if recordedInstallation != "" {
			receipt[copyInstallationField] = recordedInstallation
		}
		if recordedGeneration != "" {
			receipt[copyGenerationField] = recordedGeneration
		}
		if err = custody.Save(ctx, key, receipt); errors.Is(err, errReceiptComplete) {
			return pending(), nil
		} else if err != nil {
			return nil, err
		}
		slug = out.Slug
		job = out.JobID
	}
	if job != "" {
		done, err := s.ObserveJob(ctx, job)
		if err != nil {
			return nil, err
		}
		if !done {
			return pending(), nil
		}
	}
	if slug == "" {
		found, err := s.FindBackup(ctx, name)
		if err != nil {
			return nil, err
		}
		if found == nil {
			return pending(), nil
		}
		slug = found.Slug
	}
	info, err := s.BackupInfo(ctx, slug)
	if err != nil {
		return nil, err
	}
	platform, err := s.Observe(ctx)
	if err != nil {
		return nil, err
	}
	entityIDs, err := core.EntityIDs(ctx)
	if err != nil {
		return nil, err
	}
	reader, err := s.DownloadFullBackup(ctx, slug)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	archive, err := archives.Put(ctx, key, reader)
	if err != nil {
		return nil, err
	}
	out := proof("native_full_backup", "encrypted", "off_instance", "immutable", "integrity_verified", "key_separate_custody", "configuration_inventory_retained", "versions_retained")
	out["archive_target"] = target
	out["backup_approval"] = approval
	out["archive_ref"] = archive.ObjectKey
	out["archive_sha256"] = archive.SHA256
	out["archive_bytes"] = archive.Bytes
	out["archive_etag"] = archive.ETag
	out["recovery_key_ref"] = key
	out["slug"] = slug
	out["backup_info"] = info
	out["platform_observation"] = platform
	out["entity_ids"] = entityIDs
	out["dependency_assessment_ref"] = dependencyRef
	out[sourceRecordField] = record
	if recordedInstallation != "" {
		out[copyInstallationField] = recordedInstallation
	}
	if recordedGeneration != "" {
		out[copyGenerationField] = recordedGeneration
	}
	out["complete"] = true
	if err = custody.Save(ctx, key, out); errors.Is(err, errReceiptComplete) {
		// A parallel call finished first; the next one reads its receipt.
		return pending(), nil
	} else if err != nil {
		return nil, err
	}
	return answered(out), nil
}
