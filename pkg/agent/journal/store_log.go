package journal

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

const (
	logName      = "journal.log"
	lockName     = "journal.lock"
	magic        = "KGJRNL1\n"
	headerSize   = 16
	recHeaderLen = 8
	// maxRecordExtra is the headroom over MaxResultBytes for the JSON envelope.
	maxRecordExtra = 1 << 20
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

type tombstone struct {
	Digest    string    `json:"digest"`
	ExpiresAt time.Time `json:"expires_at"`
}

type record struct {
	Kind       string        `json:"k"`
	ID         string        `json:"id,omitempty"`
	At         time.Time     `json:"at"`
	Intent     *Intent       `json:"intent,omitempty"`
	Executor   *ExecutorRef  `json:"executor,omitempty"`
	Result     *ResultRecord `json:"result,omitempty"`
	Revision   int64         `json:"rev,omitempty"`
	Rejected   bool          `json:"rejected,omitempty"`
	Generation int64         `json:"gen,omitempty"`
	Tombstone  *tombstone    `json:"tombstone,omitempty"`
}

func (s *Store) createLog(path string) error {
	file, err := privatefs.OpenFile(s.root, path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	header := make([]byte, headerSize)
	copy(header, magic)
	binary.LittleEndian.PutUint32(header[len(magic):], SchemaVersion)
	if _, err := file.WriteAt(header, 0); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := syncDir(s.root); err != nil {
		_ = file.Close()
		return err
	}
	s.file = file
	s.size = headerSize
	return nil
}

func decodeRecord(data []byte, offset, maxRecord int64) (record, int64, error) {
	total := int64(len(data))
	if total-offset < recHeaderLen {
		return record{}, offset, errTornTail
	}
	length := int64(binary.LittleEndian.Uint32(data[offset : offset+4]))
	sum := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
	if length > maxRecord {
		return record{}, offset, fmt.Errorf("record at offset %d declares %d bytes", offset, length)
	}
	end := offset + recHeaderLen + length
	if end > total {
		return record{}, offset, errTornTail
	}
	payload := data[offset+recHeaderLen : end]
	if crc32.Checksum(payload, crcTable) != sum {
		if end == total {
			return record{}, offset, errTornTail
		}
		return record{}, offset, fmt.Errorf("checksum mismatch at offset %d", offset)
	}
	var rec record
	if err := json.Unmarshal(payload, &rec); err != nil {
		return record{}, offset, fmt.Errorf("record at offset %d is not valid: %v", offset, err)
	}
	return rec, end, nil
}

var errTornTail = errors.New("torn tail")

func encodeRecord(rec record) ([]byte, error) {
	payload, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	if len(payload) > math.MaxUint32 {
		return nil, ErrEntryTooLarge
	}
	buf := make([]byte, recHeaderLen+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(payload))) // #nosec G115 -- bounded above.
	binary.LittleEndian.PutUint32(buf[4:8], crc32.Checksum(payload, crcTable))
	copy(buf[recHeaderLen:], payload)
	return buf, nil
}

// appendLocked makes one record durable and applies it. The in-memory state
// changes only after fsync returned, so a caller is told "durable" only when
// it is.
func (s *Store) appendLocked(rec record) error {
	if s.denied != nil {
		return s.denied
	}
	rec.At = s.opts.Now()
	buf, err := encodeRecord(rec)
	if err != nil {
		return err
	}
	if int64(len(buf)) > s.opts.MaxResultBytes+maxRecordExtra {
		return ErrEntryTooLarge
	}
	if _, err := s.file.WriteAt(buf, s.size); err != nil {
		return s.failWriteLocked(err)
	}
	if err := s.file.Sync(); err != nil {
		return s.failWriteLocked(err)
	}
	if err := s.apply(rec); err != nil {
		// The record was validated by the caller; a failure here is a logic
		// error. The record is already durable, so stop accepting writes.
		s.denied = &DeniedError{Reason: ReasonCorrupt, Detail: err.Error()}
		return s.denied
	}
	s.size += int64(len(buf))
	return nil
}

func (s *Store) failWriteLocked(cause error) error {
	// Remove a possibly partial record so the durable prefix stays exact. If
	// even that fails the file can no longer be trusted for appends.
	if truncErr := s.file.Truncate(s.size); truncErr != nil {
		s.denied = &DeniedError{Reason: ReasonWriteFailed, Detail: cause.Error() + "; " + truncErr.Error()}
		return s.denied
	}
	reason := ReasonWriteFailed
	if isNoSpace(cause) {
		reason = ReasonFull
	}
	s.denied = &DeniedError{Reason: reason, Detail: cause.Error()}
	return s.denied
}
