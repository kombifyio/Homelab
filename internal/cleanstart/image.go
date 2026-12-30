package cleanstart

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// chunkSource reads the published image over HTTP range requests. It hands out
// bytes only from chunks whose digest matched the signed manifest.
type chunkSource struct {
	ctx      context.Context
	manifest *Manifest
	// keep holds the whole image in memory; otherwise only the newest chunks.
	keep   bool
	chunks map[int64][]byte
	order  []int64
	// patient is set once the disk has been touched: from then on there is no
	// old system to return to, so a lost network is waited out.
	patient bool
	report  func(string)
}

const cachedChunks = 3

func newChunkSource(ctx context.Context, m *Manifest, report func(string)) *chunkSource {
	return &chunkSource{ctx: ctx, manifest: m, chunks: map[int64][]byte{}, report: report}
}

func (s *chunkSource) chunk(index int64) ([]byte, error) {
	if data, ok := s.chunks[index]; ok {
		return data, nil
	}
	const attempts = 6
	for attempt := 1; ; attempt++ {
		data, err := s.fetch(index)
		if err == nil {
			if !s.keep && len(s.order) >= cachedChunks {
				delete(s.chunks, s.order[0])
				s.order = s.order[1:]
			}
			s.chunks[index] = data
			s.order = append(s.order, index)
			return data, nil
		}
		if s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		if attempt >= attempts && !s.patient {
			return nil, fmt.Errorf("download image block %d: %w", index, err)
		}
		s.report(fmt.Sprintf("image block %d: %v; trying again", index, err))
		select {
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-time.After(time.Duration(min(attempt, 10)) * 3 * time.Second):
		}
	}
}

func (s *chunkSource) fetch(index int64) ([]byte, error) {
	img := &s.manifest.Image
	start := index * img.ChunkSize
	end := min(start+img.ChunkSize, img.Size)
	if index < 0 || start >= img.Size {
		return nil, errors.New("read beyond the image")
	}
	data := make([]byte, 0, end-start)
	var partStart int64
	for _, part := range img.Parts {
		partEnd := partStart + part.Size
		from, to := max(start, partStart), min(end, partEnd)
		if from < to {
			piece, err := s.getRange(part, from-partStart, to-partStart)
			if err != nil {
				return nil, err
			}
			data = append(data, piece...)
		}
		partStart = partEnd
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != img.Chunks[index] {
		return nil, errors.New("the checksum does not match the signed manifest")
	}
	return data, nil
}

func (s *chunkSource) getRange(part File, from, to int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseDownloads+s.manifest.Release+"/"+part.Name, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "kombify-clean-start")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("the download server answered HTTP %d", resp.StatusCode)
	}
	data := make([]byte, to-from)
	if _, err := io.ReadFull(resp.Body, data); err != nil {
		return nil, err
	}
	return data, nil
}

// ReadAt implements io.ReaderAt over the reassembled image file.
func (s *chunkSource) ReadAt(p []byte, off int64) (int, error) {
	img := &s.manifest.Image
	read := 0
	for read < len(p) {
		at := off + int64(read)
		if at < 0 {
			return read, errors.New("negative image offset")
		}
		if at >= img.Size {
			return read, io.EOF
		}
		data, err := s.chunk(at / img.ChunkSize)
		if err != nil {
			return read, err
		}
		read += copy(p[read:], data[at%img.ChunkSize:])
	}
	return read, nil
}

// qcow2 is a reader for the standalone, zlib-compressed images `qemu-img
// convert -c` writes. It refuses every feature it does not implement.
type qcow2 struct {
	src         io.ReaderAt
	size        int64
	clusterBits uint
	l1          []uint64
	inflate     io.ReadCloser
}

const (
	qcowOffsetMask = 0x00fffffffffffe00
	qcowCompressed = 1 << 62
	qcowZero       = 1
)

func openQcow2(src io.ReaderAt, virtualSize int64) (*qcow2, error) {
	header := make([]byte, 112)
	if _, err := src.ReadAt(header, 0); err != nil {
		return nil, fmt.Errorf("read the image header: %w", err)
	}
	be32 := func(at int) uint32 { return binary.BigEndian.Uint32(header[at:]) }
	be64 := func(at int) uint64 { return binary.BigEndian.Uint64(header[at:]) }
	version := be32(4)
	if !bytes.Equal(header[:4], []byte{'Q', 'F', 'I', 0xfb}) || (version != 2 && version != 3) {
		return nil, errors.New("the image is not a qcow2 file")
	}
	q := &qcow2{src: src, clusterBits: uint(be32(20)), size: int64(be64(24))} // #nosec G115 -- must equal the manifest value below.
	if q.clusterBits < 9 || q.clusterBits > 21 || q.size != virtualSize {
		return nil, errors.New("the image header does not match its manifest")
	}
	if be64(8) != 0 || be32(32) != 0 || be32(60) != 0 {
		return nil, errors.New("the image has a backing file, encryption or snapshots")
	}
	if version == 3 && be64(72) != 0 {
		return nil, errors.New("the image uses unsupported qcow2 features")
	}
	entries := int64(be32(36))
	covered := entries << (2*q.clusterBits - 3)
	if entries <= 0 || entries > 1<<20 || covered < q.size {
		return nil, errors.New("the image index is too small")
	}
	raw := make([]byte, entries*8)
	if _, err := src.ReadAt(raw, int64(be64(40))); err != nil { // #nosec G115 -- ReadAt refuses an offset outside the image.
		return nil, fmt.Errorf("read the image index: %w", err)
	}
	q.l1 = make([]uint64, entries)
	for i := range q.l1 {
		q.l1[i] = binary.BigEndian.Uint64(raw[i*8:])
	}
	return q, nil
}

// target is the disk the image is written to.
type target interface {
	WriteAt(p []byte, off int64) (int, error)
	Zero(off, length int64) error
}

// writeTo writes every byte of the virtual disk: data clusters as they are and
// empty ranges as zeros, because the old content must not shine through.
func (q *qcow2) writeTo(ctx context.Context, dst target, progress func(done int64)) error {
	cluster := int64(1) << q.clusterBits
	perTable := cluster / 8
	table := make([]byte, cluster)
	buffer := make([]byte, cluster)
	var zeroFrom, zeroLen int64
	flushZero := func() error {
		if zeroLen == 0 {
			return nil
		}
		err := dst.Zero(zeroFrom, zeroLen)
		zeroLen = 0
		return err
	}
	loaded := int64(-1)
	for off := int64(0); off < q.size; off += cluster {
		if err := ctx.Err(); err != nil {
			return err
		}
		length := min(cluster, q.size-off)
		index := off >> q.clusterBits
		entry := uint64(0)
		if at := q.l1[index/perTable] & qcowOffsetMask; at != 0 {
			if loaded != index/perTable {
				if _, err := q.src.ReadAt(table, int64(at)); err != nil {
					return fmt.Errorf("read an image table: %w", err)
				}
				loaded = index / perTable
			}
			entry = binary.BigEndian.Uint64(table[(index%perTable)*8:])
		}
		data, err := q.cluster(entry, buffer)
		if err != nil {
			return fmt.Errorf("read the image at %d: %w", off, err)
		}
		if data == nil {
			if zeroLen == 0 {
				zeroFrom = off
			}
			zeroLen += length
			continue
		}
		if err := flushZero(); err != nil {
			return fmt.Errorf("clear the disk: %w", err)
		}
		if _, err := dst.WriteAt(data[:length], off); err != nil {
			return fmt.Errorf("write the disk at %d: %w", off, err)
		}
		progress(off + length)
	}
	if err := flushZero(); err != nil {
		return fmt.Errorf("clear the disk: %w", err)
	}
	progress(q.size)
	return nil
}

func (q *qcow2) cluster(entry uint64, buffer []byte) ([]byte, error) {
	if entry&qcowCompressed != 0 {
		shift := 62 - (q.clusterBits - 8)
		at := int64(entry & (1<<shift - 1))                     // #nosec G115 -- masked below 2^62.
		sectors := int64((entry&(qcowCompressed-1))>>shift) + 1 // #nosec G115 -- masked below 2^62.
		packed := make([]byte, sectors*512-at%512)
		// The last cluster may end before its sector count does.
		if n, err := q.src.ReadAt(packed, at); err != nil && (!errors.Is(err, io.EOF) || n == 0) {
			return nil, err
		} else {
			packed = packed[:n]
		}
		// One reader for all clusters: a new one each time costs more memory than
		// the data, on machines that have little of it.
		if q.inflate == nil {
			q.inflate = flate.NewReader(nil)
		}
		if err := q.inflate.(flate.Resetter).Reset(bytes.NewReader(packed), nil); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(q.inflate, buffer); err != nil {
			return nil, fmt.Errorf("unpack: %w", err)
		}
		return buffer, nil
	}
	at := int64(entry & qcowOffsetMask)
	if entry&qcowZero != 0 || at == 0 {
		return nil, nil
	}
	if _, err := q.src.ReadAt(buffer, at); err != nil {
		return nil, err
	}
	return buffer, nil
}
