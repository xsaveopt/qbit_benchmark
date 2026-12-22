package peer

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net"
	"time"

	"github.com/xsaveopt/qbit_benchmark/internal/metainfo"
)

const blockSize = 16 * 1024
const pipelineWindow = 64
const randomPipelineWindow = 500
const ioTimeout = 10 * time.Second

type Result struct {
	Bytes    int64
	Duration time.Duration
}

func (r Result) MBps() float64 {
	if r.Duration <= 0 {
		return 0
	}
	return float64(r.Bytes) / 1e6 / r.Duration.Seconds()
}

type Leecher struct {
	t      *metainfo.Torrent
	peerID [20]byte
	random bool
}

func NewLeecher(t *metainfo.Torrent) *Leecher {
	return &Leecher{t: t, peerID: NewPeerID()}
}

func NewRandomLeecher(t *metainfo.Torrent) *Leecher {
	l := NewLeecher(t)
	l.random = true
	return l
}

type blockReq struct {
	index, begin, length int
}

func (l *Leecher) Download(addr string) (Result, error) {
	conn, err := net.DialTimeout("tcp", addr, ioTimeout)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(ioTimeout)); err != nil {
		return Result{}, err
	}

	if err := writeHandshake(conn, l.t.InfoHash(), l.peerID); err != nil {
		return Result{}, err
	}
	if _, err := readHandshake(conn); err != nil {
		return Result{}, err
	}
	if err := writeMessage(conn, msgInterested, nil); err != nil {
		return Result{}, err
	}
	for {
		if err := conn.SetDeadline(time.Now().Add(ioTimeout)); err != nil {
			return Result{}, err
		}
		msg, err := readMessage(conn)
		if err != nil {
			return Result{}, err
		}
		if msg != nil && msg.id == msgUnchoke {
			break
		}
	}

	blocks := l.plan()
	window := pipelineWindow
	if l.random {
		window = randomPipelineWindow
	}
	start := time.Now()
	var got int64
	sendIdx := 0
	pending := make(map[[2]int]int)

	send := func() error {
		b := blocks[sendIdx]
		sendIdx++
		pending[[2]int{b.index, b.begin}] = b.length
		payload := make([]byte, 12)
		binary.BigEndian.PutUint32(payload[0:4], uint32(b.index))
		binary.BigEndian.PutUint32(payload[4:8], uint32(b.begin))
		binary.BigEndian.PutUint32(payload[8:12], uint32(b.length))
		return writeMessage(conn, msgRequest, payload)
	}

	for sendIdx < len(blocks) && sendIdx < window {
		if err := send(); err != nil {
			return Result{}, err
		}
	}

	for received := 0; received < len(blocks); {
		if err := conn.SetDeadline(time.Now().Add(ioTimeout)); err != nil {
			return Result{}, err
		}
		msg, err := readMessage(conn)
		if err != nil {
			return Result{}, err
		}
		if msg == nil || msg.id != msgPiece {
			continue
		}
		if len(msg.payload) < 8 {
			return Result{}, errors.New("peer: piece message shorter than its header")
		}
		index := int(binary.BigEndian.Uint32(msg.payload[0:4]))
		begin := int(binary.BigEndian.Uint32(msg.payload[4:8]))
		key := [2]int{index, begin}
		length, ok := pending[key]
		if !ok {
			return Result{}, errors.New("peer: received a block that was not requested")
		}
		delete(pending, key)
		data := msg.payload[8:]
		if len(data) != length || !bytes.Equal(data, l.t.Block(index, begin, length)) {
			return Result{}, errors.New("peer: received a block with bad data")
		}
		got += int64(len(data))
		received++
		if sendIdx < len(blocks) {
			if err := send(); err != nil {
				return Result{}, err
			}
		}
	}

	return Result{Bytes: got, Duration: time.Since(start)}, nil
}

func (l *Leecher) plan() []blockReq {
	order := make([]int, l.t.NumPieces())
	for i := range order {
		order[i] = i
	}
	if l.random {
		rand.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
	}
	var blocks []blockReq
	for _, i := range order {
		ps := l.t.PieceSize(i)
		for begin := 0; begin < ps; begin += blockSize {
			length := blockSize
			if begin+length > ps {
				length = ps - begin
			}
			blocks = append(blocks, blockReq{index: i, begin: begin, length: length})
		}
	}
	return blocks
}
