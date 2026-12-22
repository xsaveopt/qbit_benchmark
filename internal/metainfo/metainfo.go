package metainfo

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	mrand "math/rand"
	"os"
	"runtime"
	"sync"

	"github.com/xsaveopt/qbit_benchmark/internal/bencode"
)

const seedKey = "x_qbb_seed"

const chunkSize = 16384

type Torrent struct {
	Name        string
	PieceLength int64
	TotalSize   int64
	Seed        [16]byte

	pieces   []byte
	infoHash [20]byte
}

func New(name string, totalSize, pieceLength int64) (*Torrent, error) {
	return NewWithProgress(name, totalSize, pieceLength, func(int) {})
}

func NewWithProgress(name string, totalSize, pieceLength int64, onHashed func(bytes int)) (*Torrent, error) {
	if totalSize <= 0 {
		return nil, errors.New("metainfo: total size must be positive")
	}
	if pieceLength <= 0 || pieceLength%16384 != 0 {
		return nil, errors.New("metainfo: piece length must be a positive multiple of 16384")
	}
	t := &Torrent{Name: name, TotalSize: totalSize, PieceLength: pieceLength}
	if _, err := rand.Read(t.Seed[:]); err != nil {
		return nil, err
	}
	t.computePieces(onHashed)
	if err := t.computeInfoHash(); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *Torrent) NumPieces() int64 {
	return (t.TotalSize + t.PieceLength - 1) / t.PieceLength
}

func (t *Torrent) PieceSize(index int) int {
	if int64(index) == t.NumPieces()-1 {
		if rem := t.TotalSize % t.PieceLength; rem != 0 {
			return int(rem)
		}
	}
	return int(t.PieceLength)
}

func (t *Torrent) InfoHash() [20]byte { return t.infoHash }

func (t *Torrent) chunk(buf []byte, index, chunkIndex int) {
	a := binary.LittleEndian.Uint64(t.Seed[0:8])
	b := binary.LittleEndian.Uint64(t.Seed[8:16])
	mix := a ^ b ^ uint64(index)*0x9E3779B97F4A7C15 ^ uint64(chunkIndex)*0xC2B2AE3D27D4EB4F
	src := mrand.NewSource(int64(mix))
	_, _ = mrand.New(src).Read(buf)
}

func (t *Torrent) PieceData(index int) []byte {
	size := t.PieceSize(index)
	buf := make([]byte, size)
	for off := 0; off < size; off += chunkSize {
		end := off + chunkSize
		if end > size {
			end = size
		}
		t.chunk(buf[off:end], index, off/chunkSize)
	}
	return buf
}

func (t *Torrent) Block(index, begin, length int) []byte {
	if index < 0 || int64(index) >= t.NumPieces() || length <= 0 {
		return nil
	}
	size := t.PieceSize(index)
	if begin < 0 || begin >= size {
		return nil
	}
	end := begin + length
	if end > size {
		end = size
	}
	out := make([]byte, end-begin)
	var scratch [chunkSize]byte
	for pos := begin; pos < end; {
		ci := pos / chunkSize
		start := ci * chunkSize
		stop := start + chunkSize
		if stop > size {
			stop = size
		}
		t.chunk(scratch[:stop-start], index, ci)
		n := copy(out[pos-begin:], scratch[pos-start:stop-start])
		pos += n
	}
	return out
}

func (t *Torrent) computePieces(onHashed func(bytes int)) {
	n := int(t.NumPieces())
	t.pieces = make([]byte, n*20)
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.NumCPU())
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			h := sha1.Sum(t.PieceData(idx))
			copy(t.pieces[idx*20:], h[:])
			onHashed(t.PieceSize(idx))
		}(i)
	}
	wg.Wait()
}

func (t *Torrent) infoDict() map[string]any {
	return map[string]any{
		"name":         t.Name,
		"piece length": t.PieceLength,
		"length":       t.TotalSize,
		"pieces":       t.pieces,
		seedKey:        t.Seed[:],
	}
}

func (t *Torrent) computeInfoHash() error {
	b, err := bencode.Marshal(t.infoDict())
	if err != nil {
		return err
	}
	t.infoHash = sha1.Sum(b)
	return nil
}

func (t *Torrent) Marshal(announce string) ([]byte, error) {
	return bencode.Marshal(map[string]any{
		"announce": announce,
		"info":     t.infoDict(),
	})
}

func (t *Torrent) WriteFile(path, announce string) error {
	b, err := t.Marshal(announce)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func Load(path string) (t *Torrent, announce string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	v, err := bencode.Unmarshal(raw)
	if err != nil {
		return nil, "", err
	}
	top, ok := v.(map[string]any)
	if !ok {
		return nil, "", errors.New("metainfo: top level is not a dict")
	}
	info, ok := top["info"].(map[string]any)
	if !ok {
		return nil, "", errors.New("metainfo: missing info dict")
	}
	seed, ok := info[seedKey].([]byte)
	if !ok || len(seed) != 16 {
		return nil, "", fmt.Errorf("metainfo: not a qbit_benchmark torrent (missing %s)", seedKey)
	}
	name, _ := info["name"].([]byte)
	pieceLen, ok1 := info["piece length"].(int64)
	length, ok2 := info["length"].(int64)
	pieces, ok3 := info["pieces"].([]byte)
	if !ok1 || !ok2 || !ok3 {
		return nil, "", errors.New("metainfo: malformed info dict")
	}
	if pieceLen <= 0 {
		return nil, "", errors.New("metainfo: piece length must be positive")
	}
	if length <= 0 {
		return nil, "", errors.New("metainfo: total size must be positive")
	}
	if int64(len(pieces)) != ((length+pieceLen-1)/pieceLen)*20 {
		return nil, "", errors.New("metainfo: piece hashes do not match the torrent size")
	}
	out := &Torrent{
		Name:        string(name),
		PieceLength: pieceLen,
		TotalSize:   length,
		pieces:      pieces,
	}
	copy(out.Seed[:], seed)
	if err := out.computeInfoHash(); err != nil {
		return nil, "", err
	}
	ann, _ := top["announce"].([]byte)
	return out, string(ann), nil
}
