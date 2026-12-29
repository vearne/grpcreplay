package http2

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/gopacket/layers"
	psnet "github.com/shirou/gopsutil/v3/net"
	"github.com/stretchr/testify/assert"
	"github.com/vearne/grpcreplay/protocol"
	slog "github.com/vearne/simplelog"
	"golang.org/x/net/http2/hpack"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	testMethod     = "/SearchService/SendMuchData"
	flagEndStream  = 0x1
	flagEndHeaders = 0x4
)

// must 在条件不满足时立即终止测试
func must(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

// ---------- 构造 HTTP/2 帧 ----------

type headerEncoder struct {
	buf bytes.Buffer
	enc *hpack.Encoder
}

func newHeaderEncoder() *headerEncoder {
	var e headerEncoder
	e.enc = hpack.NewEncoder(&e.buf)
	return &e
}

func (e *headerEncoder) encode(kvs ...string) []byte {
	e.buf.Reset()
	for i := 0; i < len(kvs); i += 2 {
		_ = e.enc.WriteField(hpack.HeaderField{Name: kvs[i], Value: kvs[i+1]})
	}
	return bytes.Clone(e.buf.Bytes())
}

func (e *headerEncoder) request(kvs ...string) []byte {
	return e.encode(append([]string{":path", testMethod, "content-type", "application/grpc"}, kvs...)...)
}

func frame(streamID uint32, frameType, flags uint8, payload []byte) []byte {
	size := len(payload)
	buf := []byte{byte(size >> 16), byte(size >> 8), byte(size), frameType, flags, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(buf[5:], streamID)
	return append(buf, payload...)
}

func grpcMessage(compressed byte, payload []byte) []byte {
	buf := make([]byte, grpcHeaderSize)
	buf[0] = compressed
	binary.BigEndian.PutUint32(buf[1:], uint32(len(payload)))
	return append(buf, payload...)
}

func testFinder() PBFinder {
	return NewFilePBFinder([]string{"./testdata/common.proto", "./testdata/search.proto",
		"./testdata/another/department.proto"})
}

func requestPayload(t *testing.T, bookCount int) []byte {
	books := make([]string, 0, bookCount)
	for i := 0; i < bookCount; i++ {
		books = append(books, fmt.Sprintf(`{"name":"book-%06d","id":%d}`, i, i+1))
	}
	types, err := testFinder().Get(testMethod)
	must(t, err == nil, "unexpected error:%v", err)
	must(t, protojson.Unmarshal(
		[]byte(`{"requestId":"7","books":[`+strings.Join(books, ",")+`]}`), types.InType) == nil, "invalid json")
	data, err := proto.Marshal(types.InType)
	must(t, err == nil, "unexpected error:%v", err)
	return data
}

// ---------- 模拟 TCP 连接 ----------

type fakeConn struct {
	p         *Processor
	port      uint16
	clientSeq uint32
	serverSeq uint32
}

func startProcessor(t *testing.T, recordResponse bool) *Processor {
	slog.SetLevel(slog.FatalLevel)
	p := NewProcessor(make(chan *NetPkg, 100), recordResponse, testFinder())
	go p.ProcessTCPPkg()
	return p
}

func (c *fakeConn) packet(dir Dir, flags string, payload []byte) *NetPkg {
	pkg := &NetPkg{SrcIP: "10.0.0.1", DstIP: "10.0.0.2", Direction: dir, TCP: &layers.TCP{
		SrcPort: layers.TCPPort(c.port), DstPort: 80, Seq: c.clientSeq, Ack: c.serverSeq}}
	seq := &c.clientSeq
	if dir == DirOutcoming {
		pkg.SrcIP, pkg.DstIP = pkg.DstIP, pkg.SrcIP
		pkg.TCP.SrcPort, pkg.TCP.DstPort = pkg.TCP.DstPort, pkg.TCP.SrcPort
		pkg.TCP.Seq, pkg.TCP.Ack = c.serverSeq, c.clientSeq
		seq = &c.serverSeq
	}
	pkg.TCP.SYN = strings.Contains(flags, "S")
	pkg.TCP.ACK = strings.Contains(flags, "A")
	pkg.TCP.FIN = strings.Contains(flags, "F")
	pkg.TCP.RST = strings.Contains(flags, "R")
	pkg.TCP.Payload = payload
	*seq += uint32(len(payload))
	if pkg.TCP.SYN || pkg.TCP.FIN {
		*seq++
	}
	return pkg
}

func (c *fakeConn) client(flags string, payload []byte) {
	c.p.InputChan <- c.packet(DirIncoming, flags, payload)
}

func (c *fakeConn) server(flags string, payload []byte) {
	c.p.InputChan <- c.packet(DirOutcoming, flags, payload)
}

func dial(p *Processor, port uint16, clientSeq uint32) *fakeConn {
	c := &fakeConn{p: p, port: port, clientSeq: clientSeq, serverSeq: 900}
	c.client("S", nil)
	c.server("SA", nil)
	c.client("A", nil)
	return c
}

func recvMsg(t *testing.T, p *Processor) *protocol.Message {
	t.Helper()
	select {
	case msg := <-p.OutputChan:
		must(t, msg != nil, "OutputChan is closed")
		return msg
	case <-time.After(15 * time.Second):
		must(t, false, "no message received")
		return nil
	}
}

func stopProcessor(t *testing.T, p *Processor) {
	t.Helper()
	close(p.InputChan)
	select {
	case msg, ok := <-p.OutputChan:
		must(t, !ok, "unexpected message:%v", msg)
	case <-time.After(3 * time.Second):
		must(t, false, "processor does not exit")
	}
}

// ---------- 解析 ----------

func TestRequestParsing(t *testing.T) {
	small := grpcMessage(0, requestPayload(t, 1))
	large := grpcMessage(0, requestPayload(t, 1500))
	must(t, len(large) > 16384, "message is too small")

	var zipped bytes.Buffer
	w := gzip.NewWriter(&zipped)
	_, _ = w.Write(requestPayload(t, 1500))
	_ = w.Close()
	compressed := grpcMessage(1, zipped.Bytes())

	headers := newHeaderEncoder().request("x-big", strings.Repeat("Zq9", 50))
	fullHeader := frame(1, FrameTypeHeader, flagEndHeaders, headers)
	settings := frame(0, FrameTypeSetting, 0, nil)

	cases := []struct {
		name   string
		frames [][]byte
		books  int
	}{
		{"simple", [][]byte{fullHeader, frame(1, FrameTypeData, flagEndStream, small)}, 1},
		{"header block split inside a field", [][]byte{
			frame(1, FrameTypeHeader, 0, headers[:len(headers)-20]),
			frame(1, FrameTypeContinuation, 0, headers[len(headers)-20:len(headers)-10]),
			frame(1, FrameTypeContinuation, flagEndHeaders, headers[len(headers)-10:]),
			frame(1, FrameTypeData, flagEndStream, small)}, 1},
		{"END_STREAM on HEADERS without END_HEADERS", [][]byte{
			frame(1, FrameTypeHeader, flagEndStream, headers[:10]),
			frame(1, FrameTypeContinuation, flagEndHeaders, headers[10:])}, 0},
		{"message split into DATA frames", [][]byte{fullHeader,
			frame(1, FrameTypeData, 0, large[:16384]),
			frame(1, FrameTypeData, flagEndStream, large[16384:])}, 1500},
		{"last DATA frame shorter than gRPC header", [][]byte{fullHeader,
			frame(1, FrameTypeData, 0, small[:len(small)-3]),
			frame(1, FrameTypeData, flagEndStream, small[len(small)-3:])}, 1},
		{"gRPC header split", [][]byte{fullHeader,
			frame(1, FrameTypeData, 0, small[:2]),
			frame(1, FrameTypeData, 0, small[2:]),
			frame(1, FrameTypeData, flagEndStream, nil)}, 1},
		{"compressed message split", [][]byte{fullHeader,
			frame(1, FrameTypeData, 0, compressed[:100]),
			frame(1, FrameTypeData, flagEndStream, compressed[100:])}, 1500},
	}

	for _, c := range cases {
		stream := append([]byte(PrefaceSTD), settings...)
		stream = append(stream, bytes.Join(c.frames, nil)...)
		// preface 与后续帧粘包、preface 本身被拆开，都不应影响结果
		for _, segmentSize := range []int{10, ConnectionPrefaceSize, 1460, len(stream)} {
			t.Run(fmt.Sprintf("%s/segment=%d", c.name, segmentSize), func(t *testing.T) {
				p := startProcessor(t, false)
				conn := dial(p, 5000, 100)
				for rest := stream; len(rest) > 0; {
					n := min(segmentSize, len(rest))
					conn.client("A", rest[:n])
					rest = rest[n:]
				}
				msg := recvMsg(t, p)
				assert.Equal(t, testMethod, msg.Method)
				assert.Equal(t, strings.Repeat("Zq9", 50), msg.Request.Headers["x-big"])
				assert.Equal(t, c.books, strings.Count(msg.Request.Body, "book-"))
				stopProcessor(t, p)
			})
		}
	}
}

func TestInvalidFrames(t *testing.T) {
	headers := newHeaderEncoder().request()
	cases := map[string][]byte{
		"padding longer than payload": frame(1, FrameTypeData, 0x8|flagEndStream, []byte{200, 1}),
		"incomplete gRPC message":     frame(1, FrameTypeData, flagEndStream, []byte{0, 0, 0, 0, 9, 1}),
		"unexpected CONTINUATION":     frame(1, FrameTypeContinuation, flagEndHeaders, headers),
		"invalid header block":        frame(3, FrameTypeHeader, flagEndHeaders, []byte{0xff, 0xff}),
	}
	for name, invalid := range cases {
		t.Run(name, func(t *testing.T) {
			p := startProcessor(t, false)
			bad := dial(p, 5000, 100)
			bad.client("A", []byte(PrefaceSTD))
			bad.client("A", frame(1, FrameTypeHeader, flagEndHeaders, headers))
			bad.client("A", invalid)
			// 放弃解析的连接不能阻塞其它连接
			for i := 0; i < 300; i++ {
				bad.client("A", frame(0, FrameTypePing, 0, make([]byte, 8)))
			}

			good := dial(p, 5001, 100)
			good.client("A", []byte(PrefaceSTD))
			good.client("A", frame(1, FrameTypeHeader, flagEndHeaders|flagEndStream, newHeaderEncoder().request()))
			assert.Equal(t, testMethod, recvMsg(t, p).Method)
			stopProcessor(t, p)
		})
	}
}

func TestStreamsDoNotCollide(t *testing.T) {
	p := startProcessor(t, false)
	conn := dial(p, 5000, 100)
	conn.client("A", []byte(PrefaceSTD))
	enc := newHeaderEncoder()
	body := grpcMessage(0, requestPayload(t, 1))
	conn.client("A", frame(1, FrameTypeHeader, flagEndHeaders, enc.request("who", "stream1")))
	conn.client("A", frame(10001, FrameTypeHeader, flagEndHeaders, enc.request("who", "stream10001")))
	conn.client("A", frame(1, FrameTypeData, flagEndStream, body))
	assert.Equal(t, "stream1", recvMsg(t, p).Request.Headers["who"])
	conn.client("A", frame(10001, FrameTypeData, flagEndStream, body))
	assert.Equal(t, "stream10001", recvMsg(t, p).Request.Headers["who"])
	stopProcessor(t, p)
}

func TestRecordResponse(t *testing.T) {
	p := startProcessor(t, true)
	conn := dial(p, 5000, 100)
	conn.client("A", []byte(PrefaceSTD))
	// client 允许 server 使用更大的动态表
	conn.client("A", frame(0, FrameTypeSetting, 0, []byte{0, 1, 0, 1, 0, 0}))

	reqEnc, respEnc := newHeaderEncoder(), newHeaderEncoder()
	respEnc.enc.SetMaxDynamicTableSizeLimit(65536)
	respEnc.enc.SetMaxDynamicTableSize(65536)
	big := strings.Repeat("v", 3000)
	for i := 0; i < 5; i++ {
		id := uint32(2*i + 1)
		conn.client("A", frame(id, FrameTypeHeader, flagEndHeaders, reqEnc.request()))
		conn.client("A", frame(id, FrameTypeData, flagEndStream, grpcMessage(0, requestPayload(t, 1))))
		// 反复使用超过默认动态表大小(4096)的 header
		conn.server("A", frame(id, FrameTypeHeader, flagEndHeaders, respEnc.encode(
			":status", "200", "content-type", "application/grpc", "x-a", "a"+big, "x-b", "b"+big)))
		conn.server("A", frame(id, FrameTypeData, 0, grpcMessage(0, []byte{0x08, 0x07})))
		if i == 3 {
			// GOAWAY 之后，已经发出的请求仍会完成
			conn.server("A", frame(0, FrameTypeGoAway, 0, make([]byte, 8)))
		}
		conn.server("A", frame(id, FrameTypeHeader, flagEndHeaders|flagEndStream, respEnc.encode("grpc-status", "0")))

		msg := recvMsg(t, p)
		assert.Equal(t, 1, strings.Count(msg.Request.Body, "book-"))
		assert.Contains(t, msg.Response.Body, `"7"`)
		assert.Equal(t, "a"+big, msg.Response.Headers["x-a"])
		assert.Equal(t, "b"+big, msg.Response.Headers["x-b"])
		assert.Equal(t, "0", msg.Response.Headers["grpc-status"])
	}
	stopProcessor(t, p)
}

// ---------- 连接生命周期 ----------

func TestConnectionReuse(t *testing.T) {
	closers := map[string]func(c *fakeConn){
		"client closes": func(c *fakeConn) {
			c.client("FA", nil)
			c.server("FA", nil)
			c.client("A", nil)
		},
		"server closes": func(c *fakeConn) {
			c.server("FA", nil)
			c.client("A", nil)
			c.client("FA", nil)
			c.server("A", nil)
		},
		"client RST":     func(c *fakeConn) { c.client("R", nil) },
		"server RST":     func(c *fakeConn) { c.server("RA", nil) },
		"close not seen": func(c *fakeConn) {},
	}
	for name, closeConn := range closers {
		t.Run(name, func(t *testing.T) {
			p := startProcessor(t, false)
			for i := 0; i < 3; i++ {
				conn := dial(p, 6000, uint32(100+i*5000000))
				conn.client("A", []byte(PrefaceSTD))
				conn.client("A", frame(1, FrameTypeHeader, flagEndHeaders|flagEndStream, newHeaderEncoder().request()))
				assert.Equal(t, testMethod, recvMsg(t, p).Method)
				closeConn(conn)
			}
			stopProcessor(t, p)
		})
	}
}

func TestFINWithData(t *testing.T) {
	p := startProcessor(t, false)
	conn := dial(p, 6000, 100)
	conn.client("A", []byte(PrefaceSTD))
	conn.client("FA", frame(1, FrameTypeHeader, flagEndHeaders|flagEndStream, newHeaderEncoder().request()))
	assert.Equal(t, testMethod, recvMsg(t, p).Method)
	conn.server("FA", nil)
	conn.client("A", nil)
	stopProcessor(t, p)
	assert.Empty(t, p.ConnStates)
}

func TestClosedConnectionsAreReleased(t *testing.T) {
	p := startProcessor(t, true)
	before := runtime.NumGoroutine()
	for i := uint16(0); i < 50; i++ {
		conn := dial(p, 7000+i, 100)
		conn.client("A", []byte(PrefaceSTD))
		conn.client("FA", nil)
		conn.server("FA", nil)
		conn.client("A", nil)
	}
	assert.Eventually(t, func() bool {
		return len(p.InputChan) == 0 && runtime.NumGoroutine() <= before+1
	}, 3*time.Second, 10*time.Millisecond, "parsing goroutines leak")
	stopProcessor(t, p)
	assert.Empty(t, p.ConnStates)
	assert.Empty(t, p.ConnRepository)
}

func TestConnSetNoDeadlock(t *testing.T) {
	a, b := NewConnSet(), NewConnSet()
	for i := uint32(0); i < 200; i++ {
		c := DirectConn{SrcAddr: psnet.Addr{IP: "10.0.0.1", Port: i}}
		a.Add(c)
		if i%2 == 0 {
			b.Add(c)
		}
	}
	assert.Equal(t, 100, a.Intersection(b).Size())
	assert.Equal(t, 200, a.Size())

	done := make(chan struct{})
	go func() {
		defer close(done)
		stop := make(chan struct{})
		go func() {
			defer close(stop)
			for i := 0; i < 5000; i++ {
				a.Remove(DirectConn{})
			}
		}()
		for i := 0; i < 5000; i++ {
			a.RetainAll(b)
			_ = a.Intersection(b)
		}
		<-stop
	}()
	select {
	case <-done:
		assert.Equal(t, 100, a.Size())
	case <-time.After(20 * time.Second):
		must(t, false, "deadlock")
	}
}
