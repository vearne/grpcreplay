package http2

import (
	"github.com/google/gopacket/layers"
	"github.com/stretchr/testify/assert"
	slog "github.com/vearne/simplelog"
	"io"
	"strings"
	"testing"
)

func TestSocketBufferSequence1(t *testing.T) {
	slog.SetLevel(slog.DebugLevel)
	buffer := NewTCPBuffer()
	buffer.expectedSeq = 1000

	var tcpPkgA layers.TCP
	tcpPkgA.Seq = 1000
	tcpPkgA.Payload = []byte("aaaaaaaaaa")

	var tcpPkgB layers.TCP
	tcpPkgB.Seq = 1010
	tcpPkgB.Payload = []byte("bbbbbbbbbb")

	var tcpPkgC layers.TCP
	tcpPkgC.Seq = 1020
	tcpPkgC.Payload = []byte("cccccccccc")

	buffer.AddTCP(&tcpPkgA)
	buffer.AddTCP(&tcpPkgC)
	buffer.AddTCP(&tcpPkgB)
	//buffer.AddTCP(&tcpPkgA)

	buf := make([]byte, 1024)
	n, err := io.ReadAtLeast(buffer, buf, 30)
	// assert equality
	assert.Equal(t, 30, n, "read data")
	assert.Equal(t, "aaaaaaaaaabbbbbbbbbbcccccccccc", string(buf[0:n]), "read data")
	// assert for nil (good for errors)
	assert.Nil(t, err)
}

func TestSocketBufferSequence2(t *testing.T) {
	slog.SetLevel(slog.DebugLevel)
	buffer := NewTCPBuffer()
	buffer.expectedSeq = 1000

	var tcpPkgA layers.TCP
	tcpPkgA.Seq = 1000
	tcpPkgA.Payload = []byte("aaaaaaaaaa")

	var tcpPkgB layers.TCP
	tcpPkgB.Seq = 1010
	tcpPkgB.Payload = []byte("bbbbbbbbbb")

	var tcpPkgC layers.TCP
	tcpPkgC.Seq = 1020
	tcpPkgC.Payload = []byte("cccccccccc")

	var tcpPkgD layers.TCP
	tcpPkgD.Seq = 1030
	tcpPkgD.Payload = []byte("dddddddddd")

	buffer.AddTCP(&tcpPkgA)
	buffer.AddTCP(&tcpPkgD)
	buffer.AddTCP(&tcpPkgC)
	buffer.AddTCP(&tcpPkgB)

	buf := make([]byte, 1024)
	n, err := io.ReadAtLeast(buffer, buf, 40)
	// assert equality
	assert.Equal(t, 40, n, "read data")
	assert.Equal(t, "aaaaaaaaaabbbbbbbbbbccccccccccdddddddddd", string(buf[0:n]), "read data")
	// assert for nil (good for errors)
	assert.Nil(t, err)
}

func TestSocketBufferSequence3(t *testing.T) {
	slog.SetLevel(slog.DebugLevel)
	buffer := NewTCPBuffer()
	buffer.expectedSeq = 1000

	var tcpPkgA layers.TCP
	tcpPkgA.Seq = 1000
	tcpPkgA.Payload = []byte("aaaaaaaaaa")

	var tcpPkgB layers.TCP
	tcpPkgB.Seq = 1010
	tcpPkgB.Payload = []byte("bbbbbbbbbb")

	var tcpPkgC layers.TCP
	tcpPkgC.Seq = 1020
	tcpPkgC.Payload = []byte("cccccccccc")

	var tcpPkgD layers.TCP
	tcpPkgD.Seq = 1030
	tcpPkgD.Payload = []byte("dddddddddd")

	buffer.AddTCP(&tcpPkgC)
	buffer.AddTCP(&tcpPkgB)
	buffer.AddTCP(&tcpPkgA)
	buffer.AddTCP(&tcpPkgD)

	buf := make([]byte, 1024)
	n, err := io.ReadAtLeast(buffer, buf, 40)
	// assert equality
	assert.Equal(t, 40, n, "read data")
	assert.Equal(t, "aaaaaaaaaabbbbbbbbbbccccccccccdddddddddd", string(buf[0:n]), "read data")
	// assert for nil (good for errors)
	assert.Nil(t, err)
}

func TestSocketBufferSequence4(t *testing.T) {
	slog.SetLevel(slog.DebugLevel)
	buffer := NewTCPBuffer()
	buffer.expectedSeq = 1000

	var tcpPkgA layers.TCP
	tcpPkgA.Seq = 1000
	tcpPkgA.Payload = []byte("aaaaaaaaaa")

	var tcpPkgB layers.TCP
	tcpPkgB.Seq = 1010
	tcpPkgB.Payload = []byte("bbbbbbbbbb")

	var tcpPkgC layers.TCP
	tcpPkgC.Seq = 1020
	tcpPkgC.Payload = []byte("cccccccccc")

	var tcpPkgD layers.TCP
	tcpPkgD.Seq = 1030
	tcpPkgD.Payload = []byte("dddddddddd")

	buffer.AddTCP(&tcpPkgC)
	buffer.AddTCP(&tcpPkgB)
	buffer.AddTCP(&tcpPkgA)
	buffer.AddTCP(&tcpPkgD)

	buf := make([]byte, 5)
	for _, str := range []string{"aaaaa", "aaaaa", "bbbbb", "bbbbb",
		"ccccc", "ccccc", "ddddd", "ddddd"} {
		n, err := io.ReadFull(buffer, buf)
		// assert equality
		assert.Equal(t, 5, n, "read data")
		assert.Equal(t, str, string(buf[0:n]), "read data")
		// assert for nil (good for errors)
		assert.Nil(t, err)
	}
}

func TestSocketBufferWrapAround1(t *testing.T) {
	slog.SetLevel(slog.DebugLevel)
	buffer := NewTCPBuffer()
	buffer.expectedSeq = 4294967290

	var tcpPkgA layers.TCP
	tcpPkgA.Seq = 4294967290
	tcpPkgA.Payload = []byte("aaaaaaaaaa")

	var tcpPkgB layers.TCP
	tcpPkgB.Seq = 4
	tcpPkgB.Payload = []byte("bbbbbbbbbb")

	var tcpPkgC layers.TCP
	tcpPkgC.Seq = 14
	tcpPkgC.Payload = []byte("cccccccccc")

	buffer.AddTCP(&tcpPkgA)
	buffer.AddTCP(&tcpPkgC)
	buffer.AddTCP(&tcpPkgB)
	buffer.AddTCP(&tcpPkgA)

	buf := make([]byte, 1024)
	n, err := io.ReadAtLeast(buffer, buf, 30)
	// assert equality
	assert.Equal(t, 30, n, "read data")
	assert.Equal(t, "aaaaaaaaaabbbbbbbbbbcccccccccc", string(buf[0:n]), "read data")
	// assert for nil (good for errors)
	assert.Nil(t, err)
}

func TestSocketBufferWrapAround2(t *testing.T) {
	slog.SetLevel(slog.DebugLevel)
	buffer := NewTCPBuffer()
	buffer.expectedSeq = 4294967290

	var tcpPkgA layers.TCP
	tcpPkgA.Seq = 4294967290
	tcpPkgA.Payload = []byte("aaaaaaaaaa")

	var tcpPkgB layers.TCP
	tcpPkgB.Seq = 4
	tcpPkgB.Payload = []byte("bbbbbbbbbb")

	var tcpPkgC layers.TCP
	tcpPkgC.Seq = 14
	tcpPkgC.Payload = []byte("cccccccccc")

	buffer.AddTCP(&tcpPkgB)
	buffer.AddTCP(&tcpPkgA)
	buffer.AddTCP(&tcpPkgC)
	buffer.AddTCP(&tcpPkgA)

	buf := make([]byte, 1024)
	n, err := io.ReadAtLeast(buffer, buf, 30)
	// assert equality
	assert.Equal(t, 30, n, "read data")
	assert.Equal(t, "aaaaaaaaaabbbbbbbbbbcccccccccc", string(buf[0:n]), "read data")
	// assert for nil (good for errors)
	assert.Nil(t, err)
}

func TestSocketBufferWrapAround3(t *testing.T) {
	slog.SetLevel(slog.DebugLevel)
	buffer := NewTCPBuffer()
	buffer.expectedSeq = 4294967290

	var tcpPkgA layers.TCP
	tcpPkgA.Seq = 4294967290
	tcpPkgA.Payload = []byte("aaaaaaaaaa")

	var tcpPkgB layers.TCP
	tcpPkgB.Seq = 4
	tcpPkgB.Payload = []byte("bbbbbbbbbb")

	var tcpPkgC layers.TCP
	tcpPkgC.Seq = 14
	tcpPkgC.Payload = []byte("cccccccccc")

	buffer.AddTCP(&tcpPkgA)
	buffer.AddTCP(&tcpPkgB)
	buffer.AddTCP(&tcpPkgC)

	buf := make([]byte, 1024)
	n, err := io.ReadAtLeast(buffer, buf, 30)
	// assert equality
	assert.Equal(t, 30, n, "read data")
	assert.Equal(t, "aaaaaaaaaabbbbbbbbbbcccccccccc", string(buf[0:n]), "read data")
	// assert for nil (good for errors)
	assert.Nil(t, err)
}

func TestValidPackage(t *testing.T) {
	testCases := []struct {
		expectedSeq   uint32
		maxWindowSize uint32
		pkgSeq        uint32
		expected      bool
	}{
		// case 1
		{4294966995, 10000, 4294967095, true},
		{4294966995, 10000, 9500, true},
		{4294966995, 10000, 4294946995, false},
		// case 2
		{10000, 10000, 10200, true},
		{10000, 10000, 3000, false},
		{10000, 10000, 20300, false},
	}
	for _, testCase := range testCases {
		actual := validPackage(testCase.expectedSeq, testCase.maxWindowSize, testCase.pkgSeq)
		assert.Equal(t, testCase.expected, actual, "Not consistent with expectations")
	}
}

func newSegment(seq uint32, data string) *layers.TCP {
	var pkg layers.TCP
	pkg.Seq = seq
	pkg.Payload = []byte(data)
	return &pkg
}

// 读取已经重组好的全部数据
func drain(t *testing.T, buffer *TCPBuffer) string {
	buffer.Close()
	data, err := io.ReadAll(buffer)
	assert.Nil(t, err)
	return string(data)
}

func TestSocketBufferSeqReachesMax(t *testing.T) {
	// 下一个序号恰好是 2^32-1
	buffer := NewTCPBuffer()
	buffer.SetExpectedSeq(4294967285)
	buffer.AddTCP(newSegment(4294967285, "aaaaaaaaaa"))
	buffer.AddTCP(newSegment(4294967295, "bbbbbbbbbb"))
	buffer.AddTCP(newSegment(9, "cccccccccc"))
	assert.Equal(t, "aaaaaaaaaabbbbbbbbbbcccccccccc", drain(t, buffer))
}

func TestSocketBufferOverlap(t *testing.T) {
	buffer := NewTCPBuffer()
	buffer.SetExpectedSeq(1000)
	buffer.AddTCP(newSegment(1000, "aaaaa"))
	buffer.AddTCP(newSegment(1010, "ccccc"))
	buffer.AddTCP(newSegment(1008, "bbcc"))
	// 重传时合并了新的数据
	buffer.AddTCP(newSegment(1000, "aaaaabbbbb"))
	buffer.AddTCP(newSegment(1000, "aaaaa"))
	assert.Equal(t, "aaaaabbbbbccccc", drain(t, buffer))
}

func TestSocketBufferLargeWindow(t *testing.T) {
	const size, count = 1460, 90
	segment := strings.Repeat("x", size)
	buffer := NewTCPBuffer()
	buffer.SetExpectedSeq(1000)
	for i := 1; i < count; i++ {
		buffer.AddTCP(newSegment(uint32(1000+i*size), segment))
	}
	buffer.AddTCP(newSegment(1000, segment))
	assert.Equal(t, size*count, len(drain(t, buffer)))
}

func TestSocketBufferLostPackage(t *testing.T) {
	// 空洞一直没有被填补，应放弃该连接，而不是无限缓存
	const size = 1 << 20
	segment := strings.Repeat("x", size)
	buffer := NewTCPBuffer()
	buffer.SetExpectedSeq(0)
	for i := 1; i <= MaxPendingSize/size+1; i++ {
		buffer.AddTCP(newSegment(uint32(i*size), segment))
	}
	n, err := buffer.Read(make([]byte, 10))
	assert.Equal(t, 0, n)
	assert.Equal(t, io.EOF, err)
}
