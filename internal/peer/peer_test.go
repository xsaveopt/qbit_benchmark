package peer

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/xsaveopt/qbit_benchmark/internal/metainfo"
	"github.com/xsaveopt/qbit_benchmark/internal/metrics"
)

func startSeeder(t *testing.T, tor *metainfo.Torrent) (string, *metrics.App) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	m := metrics.NewApp()
	go func() { _ = NewSeeder(tor, m).Serve(ln) }()
	return ln.Addr().String(), m
}

func testTorrent(t *testing.T, totalSize int64) *metainfo.Torrent {
	t.Helper()
	tor, err := metainfo.New("test", totalSize, 65536)
	if err != nil {
		t.Fatal(err)
	}
	return tor
}

func TestNewPeerIDIsUniqueAndTagged(t *testing.T) {
	a := NewPeerID()
	b := NewPeerID()
	if a == b {
		t.Fatal("two peer ids came out identical")
	}
	if !bytes.HasPrefix(a[:], []byte("-QB5000-")) {
		t.Fatalf("peer id %q lacks the client prefix", a)
	}
}

func TestHandshakeRoundTrip(t *testing.T) {
	want := [20]byte{1, 2, 3}
	var buf bytes.Buffer
	if err := writeHandshake(&buf, want, NewPeerID()); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 68 {
		t.Fatalf("handshake is %d bytes, want 68", buf.Len())
	}
	got, err := readHandshake(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("infohash = %x, want %x", got, want)
	}
}

func TestReadHandshakeRejectsWrongProtocol(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteByte(19)
	buf.WriteString("NotTorrent protocol")
	buf.Write(make([]byte, 48))
	if _, err := readHandshake(&buf); err == nil {
		t.Fatal("expected an error for a bad protocol string")
	}
}

func TestReadHandshakeRejectsTruncatedInput(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteByte(19)
	buf.WriteString("BitTorrent")
	if _, err := readHandshake(&buf); err == nil {
		t.Fatal("expected an error for a truncated handshake")
	}
}

func TestMessageRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte{9, 8, 7}
	if err := writeMessage(&buf, msgPiece, payload); err != nil {
		t.Fatal(err)
	}
	msg, err := readMessage(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if msg.id != msgPiece || !bytes.Equal(msg.payload, payload) {
		t.Fatalf("got id=%d payload=%v", msg.id, msg.payload)
	}
}

func TestKeepAliveDecodesAsNilMessage(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, 0})
	msg, err := readMessage(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if msg != nil {
		t.Fatalf("keep-alive decoded as %#v, want nil", msg)
	}
}

func TestLeecherDownloadsWholeTorrent(t *testing.T) {
	tor := testTorrent(t, 5*65536+1234)
	addr, m := startSeeder(t, tor)

	res, err := NewLeecher(tor).Download(addr)
	if err != nil {
		t.Fatal(err)
	}
	if res.Bytes != tor.TotalSize {
		t.Fatalf("downloaded %d bytes, want %d", res.Bytes, tor.TotalSize)
	}
	if res.Duration <= 0 {
		t.Fatal("duration was not measured")
	}
	if res.MBps() <= 0 {
		t.Fatal("throughput was not measured")
	}
	if got := m.BytesServed.Value(); got != tor.TotalSize {
		t.Fatalf("seeder counted %d bytes served, want %d", got, tor.TotalSize)
	}
	if got := m.Requests.Value(); got == 0 {
		t.Fatal("seeder counted no piece requests")
	}
}

func TestRandomLeecherDownloadsWholeTorrent(t *testing.T) {
	tor := testTorrent(t, 200*65536+1234)
	addr, _ := startSeeder(t, tor)

	res, err := NewRandomLeecher(tor).Download(addr)
	if err != nil {
		t.Fatal(err)
	}
	if res.Bytes != tor.TotalSize {
		t.Fatalf("downloaded %d bytes, want %d", res.Bytes, tor.TotalSize)
	}
}

func TestRandomPlanShufflesWholePieces(t *testing.T) {
	tor := testTorrent(t, 200*65536+1234)
	seen := make(map[int]bool)
	inOrder := true
	last := -1
	next := 0
	for _, b := range NewRandomLeecher(tor).plan() {
		if b.begin == 0 {
			if seen[b.index] {
				t.Fatalf("piece %d was planned twice", b.index)
			}
			seen[b.index] = true
			if b.index < last {
				inOrder = false
			}
			last, next = b.index, 0
		}
		if b.index != last || b.begin != next {
			t.Fatalf("block %d+%d interrupts piece %d at %d", b.index, b.begin, last, next)
		}
		next += b.length
	}
	if len(seen) != int(tor.NumPieces()) {
		t.Fatalf("planned %d pieces, want %d", len(seen), tor.NumPieces())
	}
	if inOrder {
		t.Fatal("pieces were planned in order")
	}
}

func TestSeederServesTheCorrectBytes(t *testing.T) {
	tor := testTorrent(t, 3*65536)
	addr, _ := startSeeder(t, tor)

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	if err := writeHandshake(conn, tor.InfoHash(), NewPeerID()); err != nil {
		t.Fatal(err)
	}
	if _, err := readHandshake(conn); err != nil {
		t.Fatal(err)
	}

	bitfield, err := readMessage(conn)
	if err != nil {
		t.Fatal(err)
	}
	if bitfield.id != msgBitfield {
		t.Fatalf("first message id = %d, want bitfield", bitfield.id)
	}
	for i := 0; i < int(tor.NumPieces()); i++ {
		if bitfield.payload[i/8]&(1<<(7-uint(i%8))) == 0 {
			t.Fatalf("bitfield does not claim piece %d", i)
		}
	}

	if err := writeMessage(conn, msgInterested, nil); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := readMessage(conn)
		if err != nil {
			t.Fatal(err)
		}
		if msg != nil && msg.id == msgUnchoke {
			break
		}
	}

	cases := []struct{ index, begin, length int }{
		{0, 0, 16384},
		{1, 16384, 16384},
		{2, 65536 - 4096, 4096},
		{0, 1000, 300},
	}
	for _, tc := range cases {
		req := make([]byte, 12)
		binary.BigEndian.PutUint32(req[0:4], uint32(tc.index))
		binary.BigEndian.PutUint32(req[4:8], uint32(tc.begin))
		binary.BigEndian.PutUint32(req[8:12], uint32(tc.length))
		if err := writeMessage(conn, msgRequest, req); err != nil {
			t.Fatal(err)
		}
		msg, err := readMessage(conn)
		if err != nil {
			t.Fatal(err)
		}
		if msg.id != msgPiece {
			t.Fatalf("response id = %d, want piece", msg.id)
		}
		gotIndex := binary.BigEndian.Uint32(msg.payload[0:4])
		gotBegin := binary.BigEndian.Uint32(msg.payload[4:8])
		if int(gotIndex) != tc.index || int(gotBegin) != tc.begin {
			t.Fatalf("got index=%d begin=%d, want %d and %d", gotIndex, gotBegin, tc.index, tc.begin)
		}
		want := tor.PieceData(tc.index)[tc.begin : tc.begin+tc.length]
		if !bytes.Equal(msg.payload[8:], want) {
			t.Fatalf("payload for piece %d at %d does not match the torrent data", tc.index, tc.begin)
		}
	}
}

func TestSeederRejectsWrongInfoHash(t *testing.T) {
	served := testTorrent(t, 65536)
	other := testTorrent(t, 65536)
	addr, _ := startSeeder(t, served)

	if _, err := NewLeecher(other).Download(addr); err == nil {
		t.Fatal("expected an error when the infohash does not match")
	}
}

func TestLeecherReportsDialFailure(t *testing.T) {
	tor := testTorrent(t, 65536)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	if _, err := NewLeecher(tor).Download(addr); err == nil {
		t.Fatal("expected an error when nothing is listening")
	}
}

func TestParallelLeechersEachGetEverything(t *testing.T) {
	tor := testTorrent(t, 4*65536)
	addr, m := startSeeder(t, tor)

	const n = 4
	results := make([]Result, n)
	errs := make([]error, n)
	done := make(chan int, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			results[i], errs[i] = NewLeecher(tor).Download(addr)
			done <- i
		}(i)
	}
	for i := 0; i < n; i++ {
		<-done
	}
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("connection %d failed: %v", i, errs[i])
		}
		if results[i].Bytes != tor.TotalSize {
			t.Fatalf("connection %d got %d bytes, want %d", i, results[i].Bytes, tor.TotalSize)
		}
	}
	if got, want := m.BytesServed.Value(), int64(n)*tor.TotalSize; got != want {
		t.Fatalf("seeder counted %d bytes served, want %d", got, want)
	}
	deadline := time.Now().Add(5 * time.Second)
	for m.ActiveConns.Value() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := m.ActiveConns.Value(); got != 0 {
		t.Fatalf("%d connections still counted as open", got)
	}
}

func TestResultMBpsWithoutDuration(t *testing.T) {
	if got := (Result{Bytes: 1000}).MBps(); got != 0 {
		t.Fatalf("MBps = %v, want 0", got)
	}
}

func requestPayload(index, begin, length uint32) []byte {
	payload := make([]byte, 12)
	binary.BigEndian.PutUint32(payload[0:4], index)
	binary.BigEndian.PutUint32(payload[4:8], begin)
	binary.BigEndian.PutUint32(payload[8:12], length)
	return payload
}

func handshakeAndUnchoke(t *testing.T, addr string, tor *metainfo.Torrent) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := writeHandshake(conn, tor.InfoHash(), NewPeerID()); err != nil {
		t.Fatal(err)
	}
	if _, err := readHandshake(conn); err != nil {
		t.Fatal(err)
	}
	if err := writeMessage(conn, msgInterested, nil); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := readMessage(conn)
		if err != nil {
			t.Fatal(err)
		}
		if msg != nil && msg.id == msgUnchoke {
			return conn
		}
	}
}

func expectBlock(t *testing.T, conn net.Conn, tor *metainfo.Torrent, index, begin, length int) {
	t.Helper()
	msg, err := readMessage(conn)
	if err != nil {
		t.Fatal(err)
	}
	if msg == nil || msg.id != msgPiece {
		t.Fatalf("got %#v, want a piece message", msg)
	}
	if len(msg.payload) < 8 {
		t.Fatalf("piece payload is %d bytes, shorter than its header", len(msg.payload))
	}
	gotIndex := int(binary.BigEndian.Uint32(msg.payload[0:4]))
	gotBegin := int(binary.BigEndian.Uint32(msg.payload[4:8]))
	if gotIndex != index || gotBegin != begin {
		t.Fatalf("got a piece for index=%d begin=%d with %d bytes, want index=%d begin=%d", gotIndex, gotBegin, len(msg.payload)-8, index, begin)
	}
	if !bytes.Equal(msg.payload[8:], tor.Block(index, begin, length)) {
		t.Fatalf("payload for piece %d at %d does not match the torrent data", index, begin)
	}
}

func TestSeederIgnoresInvalidRequests(t *testing.T) {
	tor := testTorrent(t, 2*65536)
	cases := []struct {
		name                 string
		index, begin, length uint32
	}{
		{"index past end", 2, 0, 16384},
		{"largest index", 0xFFFFFFFF, 0, 16384},
		{"begin at piece end", 0, 65536, 16384},
		{"begin past piece end", 1, 1 << 20, 16384},
		{"largest begin", 0, 0xFFFFFFFF, 16384},
		{"zero length", 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr, m := startSeeder(t, tor)
			conn := handshakeAndUnchoke(t, addr, tor)
			if err := writeMessage(conn, msgRequest, requestPayload(tc.index, tc.begin, tc.length)); err != nil {
				t.Fatal(err)
			}
			if err := writeMessage(conn, msgRequest, requestPayload(1, 16384, 16384)); err != nil {
				t.Fatal(err)
			}
			expectBlock(t, conn, tor, 1, 16384, 16384)
			if got := m.PiecesServed.Value(); got != 1 {
				t.Fatalf("seeder counted %d pieces served, want only the valid one", got)
			}
			if got := m.BytesServed.Value(); got != 16384 {
				t.Fatalf("seeder counted %d bytes served, want 16384", got)
			}
		})
	}
}

func TestSeederSkipsMalformedMessages(t *testing.T) {
	tor := testTorrent(t, 65536)
	addr, m := startSeeder(t, tor)
	conn := handshakeAndUnchoke(t, addr, tor)

	if err := writeMessage(conn, msgRequest, []byte{0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := writeMessage(conn, 20, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := writeMessage(conn, msgRequest, requestPayload(0, 0, 16384)); err != nil {
		t.Fatal(err)
	}
	expectBlock(t, conn, tor, 0, 0, 16384)
	if got := m.Requests.Value(); got != 1 {
		t.Fatalf("seeder counted %d requests, want 1", got)
	}
}

func TestSeederDropsAHandshakeWithoutProtocol(t *testing.T) {
	tor := testTorrent(t, 65536)
	addr, _ := startSeeder(t, tor)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	ih := tor.InfoHash()
	hs := append([]byte{0}, make([]byte, 8)...)
	hs = append(hs, ih[:]...)
	hs = append(hs, make([]byte, 20)...)
	if _, err := conn.Write(hs); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatalf("seeder answered %d bytes to a handshake with an empty protocol string", n)
	}
}

func TestReadHandshakeRejectsEmptyProtocol(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteByte(0)
	buf.Write(make([]byte, 48))
	if _, err := readHandshake(&buf); err == nil {
		t.Fatal("expected an error for an empty protocol string")
	}
}

func TestReadMessageRejectsTruncatedPayload(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, 10, msgPiece, 1, 2})
	if _, err := readMessage(&buf); err == nil {
		t.Fatal("expected an error for a truncated message")
	}
}

func TestReadMessageRefusesOversizedLengthBeforeAllocating(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], 1<<28)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := readMessage(bytes.NewReader(hdr[:]))
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("expected an error for a 256 MiB message")
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Fatalf("readMessage allocated %d bytes for a length prefix it should have refused", grew)
	}
}

type pieceResponder func(w io.Writer, index, begin, length int) error

func sendPiece(w io.Writer, index, begin int, data []byte) error {
	payload := make([]byte, 8+len(data))
	binary.BigEndian.PutUint32(payload[0:4], uint32(index))
	binary.BigEndian.PutUint32(payload[4:8], uint32(begin))
	copy(payload[8:], data)
	return writeMessage(w, msgPiece, payload)
}

func startFakeSeeder(t *testing.T, tor *metainfo.Torrent, handshake bool, respond pieceResponder) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	closed := false
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		closed = true
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			conns = append(conns, conn)
			mu.Unlock()
			go serveFake(conn, tor, handshake, respond)
		}
	}()
	return ln.Addr().String()
}

func serveFake(conn net.Conn, tor *metainfo.Torrent, handshake bool, respond pieceResponder) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if !handshake {
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	if _, err := readHandshake(conn); err != nil {
		return
	}
	if err := writeHandshake(conn, tor.InfoHash(), NewPeerID()); err != nil {
		return
	}
	for {
		msg, err := readMessage(conn)
		if err != nil {
			return
		}
		if msg == nil {
			continue
		}
		switch msg.id {
		case msgInterested:
			if err := writeMessage(conn, msgUnchoke, nil); err != nil {
				return
			}
		case msgRequest:
			if len(msg.payload) < 12 || respond == nil {
				continue
			}
			index := int(binary.BigEndian.Uint32(msg.payload[0:4]))
			begin := int(binary.BigEndian.Uint32(msg.payload[4:8]))
			length := int(binary.BigEndian.Uint32(msg.payload[8:12]))
			if err := respond(conn, index, begin, length); err != nil {
				return
			}
		}
	}
}

func downloadWithin(t *testing.T, tor *metainfo.Torrent, addr string, limit time.Duration) (Result, error) {
	t.Helper()
	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := NewLeecher(tor).Download(addr)
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		return o.res, o.err
	case <-time.After(limit):
		t.Fatalf("Download did not return within %s", limit)
		return Result{}, nil
	}
}

func TestLeecherGivesUpOnASilentPeer(t *testing.T) {
	tor := testTorrent(t, 2*65536)
	cases := []struct {
		name      string
		handshake bool
	}{
		{"silent before the handshake", false},
		{"silent after unchoking", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := startFakeSeeder(t, tor, tc.handshake, nil)
			if _, err := downloadWithin(t, tor, addr, 15*time.Second); err == nil {
				t.Fatal("expected an error from a peer that never answers")
			}
		})
	}
}

func TestLeecherAcceptsAnHonestFakePeer(t *testing.T) {
	tor := testTorrent(t, 2*65536+1000)
	addr := startFakeSeeder(t, tor, true, func(w io.Writer, index, begin, length int) error {
		return sendPiece(w, index, begin, tor.Block(index, begin, length))
	})
	res, err := downloadWithin(t, tor, addr, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Bytes != tor.TotalSize {
		t.Fatalf("downloaded %d bytes, want %d", res.Bytes, tor.TotalSize)
	}
}

func TestLeecherRejectsBadPieces(t *testing.T) {
	tor := testTorrent(t, 2*65536)
	cases := []struct {
		name    string
		respond func(tor *metainfo.Torrent) pieceResponder
	}{
		{"block at an offset that was never requested", func(tor *metainfo.Torrent) pieceResponder {
			return func(w io.Writer, index, begin, length int) error {
				return sendPiece(w, index, begin+1, make([]byte, length))
			}
		}},
		{"block for a piece that does not exist", func(tor *metainfo.Torrent) pieceResponder {
			return func(w io.Writer, index, begin, length int) error {
				return sendPiece(w, index+100, begin, make([]byte, length))
			}
		}},
		{"block with corrupt data", func(tor *metainfo.Torrent) pieceResponder {
			return func(w io.Writer, index, begin, length int) error {
				data := tor.Block(index, begin, length)
				for i := range data {
					data[i] ^= 0xFF
				}
				return sendPiece(w, index, begin, data)
			}
		}},
		{"block shorter than requested", func(tor *metainfo.Torrent) pieceResponder {
			return func(w io.Writer, index, begin, length int) error {
				return sendPiece(w, index, begin, tor.Block(index, begin, length/2))
			}
		}},
		{"piece message shorter than its header", func(tor *metainfo.Torrent) pieceResponder {
			return func(w io.Writer, index, begin, length int) error {
				return writeMessage(w, msgPiece, []byte{0, 0, 0, 0})
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := startFakeSeeder(t, tor, true, tc.respond(tor))
			res, err := downloadWithin(t, tor, addr, 15*time.Second)
			if err == nil {
				t.Fatalf("Download accepted bad pieces and reported %d bytes", res.Bytes)
			}
		})
	}
}
