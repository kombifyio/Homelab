package homeassistant

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"math/bits"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20"
	"golang.org/x/crypto/poly1305" //nolint:staticcheck // SecureTar v3 needs the bare MAC; no maintained AEAD in x/crypto implements libsodium's secretstream framing.
)

// SecureTar v3 is the encrypted archive format Home Assistant Core writes since
// 2026.4: Argon2id for the password and libsodium's XChaCha20-Poly1305
// secretstream in 1 MiB chunks. Only reading is implemented. Versions 1 and 2
// use AES-CBC without authentication, so a changed or truncated copy cannot be
// told from a good one; they are refused.
const (
	secureTarMagic      = "SecureTar"
	secureTarHeaderSize = 16 + 16 + 16 + 16 + 32 + 16 + 24
	secureTarChunk      = 1024 * 1024
	secureTarOverhead   = 17
	secureTarTagMessage = 0
	secureTarTagFinal   = 3
	secureTarPerson     = "SecureTarv3"
)

var (
	errArchiveFormat  = errors.New("native archive is not encrypted in the authenticated SecureTar v3 format")
	errArchiveKey     = errors.New("the emergency key does not open the native archive")
	errArchiveDamaged = errors.New("native archive is damaged or truncated")
)

type secureTarReader struct {
	source    io.Reader
	remaining int64
	key       [32]byte
	nonce     [12]byte
	plain     []byte
	chunk     []byte
	done      bool
	err       error
}

// openSecureTar checks the key against the header before any content is read.
func openSecureTar(source io.Reader, password string) (*secureTarReader, error) {
	header := make([]byte, secureTarHeaderSize)
	if _, err := io.ReadFull(source, header[:16]); err != nil {
		return nil, errArchiveDamaged
	}
	if string(header[:9]) != secureTarMagic || header[9] != 3 || !bytes.Equal(header[10:16], make([]byte, 6)) {
		return nil, errArchiveFormat
	}
	if _, err := io.ReadFull(source, header[16:]); err != nil {
		return nil, errArchiveDamaged
	}
	size := binary.BigEndian.Uint64(header[16:24])
	if size > math.MaxInt64/2 {
		return nil, errArchiveDamaged
	}
	rootSalt, validationSalt, validationKey := header[32:48], header[48:64], header[64:96]
	streamSalt, streamHeader := header[96:112], header[112:136]
	root := argon2.IDKey([]byte(password), rootSalt, 8, 16*1024, 1, 32)
	expected := secureTarSubkey(root, validationSalt)
	if subtle.ConstantTimeCompare(expected[:], validationKey) != 1 {
		return nil, errArchiveKey
	}
	if bytes.Equal(streamSalt, validationSalt) {
		return nil, errArchiveDamaged
	}
	streamKey := secureTarSubkey(root, streamSalt)
	subkey, err := chacha20.HChaCha20(streamKey[:], streamHeader[:16])
	if err != nil {
		return nil, errArchiveDamaged
	}
	chunks := (int64(size) + secureTarChunk - 1) / secureTarChunk
	r := &secureTarReader{source: source, remaining: int64(size) + max(chunks, 1)*secureTarOverhead, chunk: make([]byte, secureTarChunk+secureTarOverhead)}
	copy(r.key[:], subkey)
	r.nonce[0] = 1
	copy(r.nonce[4:], streamHeader[16:])
	return r, nil
}

func (r *secureTarReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.plain) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.done {
			return 0, io.EOF
		}
		if r.err = r.next(); r.err != nil {
			return 0, r.err
		}
	}
	n := copy(p, r.plain)
	r.plain = r.plain[n:]
	return n, nil
}

// next authenticates one chunk before releasing any of its plaintext.
func (r *secureTarReader) next() error {
	size := min(r.remaining, int64(len(r.chunk)))
	if size < secureTarOverhead {
		return errArchiveDamaged
	}
	chunk := r.chunk[:size]
	if _, err := io.ReadFull(r.source, chunk); err != nil {
		return errArchiveDamaged
	}
	r.remaining -= size
	cipher, err := chacha20.NewUnauthenticatedCipher(r.key[:], r.nonce[:])
	if err != nil {
		return errArchiveDamaged
	}
	var block [64]byte
	cipher.XORKeyStream(block[:], block[:])
	var macKey [32]byte
	copy(macKey[:], block[:32])
	body, mac := chunk[1:size-16], chunk[size-16:]
	var tagBlock [64]byte
	tagBlock[0] = chunk[0]
	cipher.XORKeyStream(tagBlock[:], tagBlock[:])
	tag := tagBlock[0]
	tagBlock[0] = chunk[0]
	var lengths [16]byte
	binary.LittleEndian.PutUint64(lengths[8:], uint64(len(tagBlock)+len(body)))
	sum := poly1305.New(&macKey)
	_, _ = sum.Write(tagBlock[:])
	_, _ = sum.Write(body)
	// libsodium pads by the length modulo 16, not up to the next block.
	_, _ = sum.Write(make([]byte, len(body)%16))
	_, _ = sum.Write(lengths[:])
	if !sum.Verify(mac) {
		return errArchiveDamaged
	}
	last := r.remaining == 0
	if last && tag != secureTarTagFinal || !last && tag != secureTarTagMessage {
		return errArchiveDamaged
	}
	if last {
		if n, err := io.ReadFull(r.source, make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
			return errArchiveDamaged // Bytes nobody authenticated follow the final chunk.
		}
	}
	cipher.XORKeyStream(body, body)
	for i := range 8 {
		r.nonce[4+i] ^= mac[i]
	}
	counter := binary.LittleEndian.Uint32(r.nonce[:4]) + 1
	if counter == 0 && !last {
		return errArchiveDamaged // libsodium would rekey here, after 4 PiB.
	}
	binary.LittleEndian.PutUint32(r.nonce[:4], counter)
	r.plain, r.done = body, last
	return nil
}

// secureTarSubkey is BLAKE2b-256 of the empty message, keyed and with the salt
// and personalization parameters x/crypto/blake2b does not expose.
func secureTarSubkey(key, salt []byte) [32]byte {
	iv := [8]uint64{0x6a09e667f3bcc908, 0xbb67ae8584caa73b, 0x3c6ef372fe94f82b, 0xa54ff53a5f1d36f1, 0x510e527fade682d1, 0x9b05688c2b3e6c1f, 0x1f83d9abfb41bd6b, 0x5be0cd19137e2179}
	sigma := [10][16]byte{
		{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
		{11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4},
		{7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8},
		{9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13},
		{2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9},
		{12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11},
		{13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10},
		{6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5},
		{10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0},
	}
	var parameters [64]byte
	parameters[0], parameters[1], parameters[2], parameters[3] = 32, byte(len(key)), 1, 1
	copy(parameters[32:48], salt)
	copy(parameters[48:64], secureTarPerson)
	var h [8]uint64
	for i := range h {
		h[i] = iv[i] ^ binary.LittleEndian.Uint64(parameters[i*8:])
	}
	var message [128]byte
	copy(message[:], key)
	var m [16]uint64
	for i := range m {
		m[i] = binary.LittleEndian.Uint64(message[i*8:])
	}
	v := [16]uint64{h[0], h[1], h[2], h[3], h[4], h[5], h[6], h[7], iv[0], iv[1], iv[2], iv[3], iv[4] ^ uint64(len(message)), iv[5], ^iv[6], iv[7]}
	mix := func(a, b, c, d int, x, y uint64) {
		v[a] += v[b] + x
		v[d] = bits.RotateLeft64(v[d]^v[a], -32)
		v[c] += v[d]
		v[b] = bits.RotateLeft64(v[b]^v[c], -24)
		v[a] += v[b] + y
		v[d] = bits.RotateLeft64(v[d]^v[a], -16)
		v[c] += v[d]
		v[b] = bits.RotateLeft64(v[b]^v[c], -63)
	}
	for round := range 12 {
		s := sigma[round%10]
		mix(0, 4, 8, 12, m[s[0]], m[s[1]])
		mix(1, 5, 9, 13, m[s[2]], m[s[3]])
		mix(2, 6, 10, 14, m[s[4]], m[s[5]])
		mix(3, 7, 11, 15, m[s[6]], m[s[7]])
		mix(0, 5, 10, 15, m[s[8]], m[s[9]])
		mix(1, 6, 11, 12, m[s[10]], m[s[11]])
		mix(2, 7, 8, 13, m[s[12]], m[s[13]])
		mix(3, 4, 9, 14, m[s[14]], m[s[15]])
	}
	var out [32]byte
	for i := range 4 {
		binary.LittleEndian.PutUint64(out[i*8:], h[i]^v[i]^v[i+8])
	}
	return out
}
