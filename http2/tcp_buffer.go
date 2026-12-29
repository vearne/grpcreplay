package http2

import (
	"bytes"
	"io"
	"sync"

	"github.com/google/gopacket/layers"
	"github.com/huandu/skiplist"
	slog "github.com/vearne/simplelog"
)

const (
	// MaxWindowSize 是启用 window scale 后 TCP 窗口的理论上限 (RFC 7323)
	MaxWindowSize = 1 << 30
	// MaxPendingSize 是等待空洞被填补时，最多缓存的乱序数据字节数。
	// 超过该值说明抓包过程中丢了包，空洞不会再被填补。
	MaxPendingSize = 16 << 20
)

// TCPBuffer 将乱序、重复的 TCP 段重组为有序的字节流。
// SetExpectedSeq 和 AddTCP 只能由同一个 goroutine 调用，Read 只能由另一个 goroutine 调用，
// 两者之间通过 dataChannel 传递数据。
type TCPBuffer struct {
	// 乱序到达的段, key 为段在字节流中的绝对偏移(uint64，不会回绕)
	List *skiplist.SkipList
	// List 中缓存的字节数
	pendingSize int
	// 期望的下一个序号，以及它对应的绝对偏移
	expectedSeq uint32
	nextOffset  uint64

	//There is at most one reader to read
	dataChannel chan []byte
	closeChan   chan struct{}
	closeOnce   sync.Once
	buffer      *bytes.Buffer
}

// NewTCPBuffer creates and initializes a new TCPBuffer for managing ordered TCP packet delivery.
func NewTCPBuffer() *TCPBuffer {
	var sb TCPBuffer
	sb.List = skiplist.New(skiplist.Uint64)
	sb.dataChannel = make(chan []byte, 100)
	sb.closeChan = make(chan struct{})
	sb.buffer = bytes.NewBuffer([]byte{})
	return &sb
}

// SetExpectedSeq 设置字节流的起始序号，必须在第一次 AddTCP 之前调用
func (sb *TCPBuffer) SetExpectedSeq(expectedSeq uint32) {
	sb.expectedSeq = expectedSeq
}

// Close 可以重复调用。已经重组好的数据仍然可以被读取，读完之后 Read 返回 io.EOF
func (sb *TCPBuffer) Close() {
	sb.closeOnce.Do(func() {
		close(sb.closeChan)
	})
}

// may block
func (sb *TCPBuffer) Read(p []byte) (n int, err error) {
	if sb.buffer.Len() <= 0 {
		data, ok := sb.nextData()
		if !ok {
			return 0, io.EOF
		}
		sb.buffer.Reset()
		sb.buffer.Write(data)
	}
	return sb.buffer.Read(p)
}

// nextData 阻塞直到有新的数据，或者 TCPBuffer 已关闭且数据已读完
func (sb *TCPBuffer) nextData() ([]byte, bool) {
	select {
	case data := <-sb.dataChannel:
		return data, true
	case <-sb.closeChan:
	}

	// 已关闭，取走剩余的数据
	select {
	case data := <-sb.dataChannel:
		return data, true
	default:
		return nil, false
	}
}

// AddTCP 加入一个 TCP 段，并将已经连续的数据交给 reader
func (sb *TCPBuffer) AddTCP(tcpPkg *layers.TCP) {
	payload := tcpPkg.Payload
	if len(payload) <= 0 {
		return
	}

	// 借助 uint32 的自然溢出处理序号回绕
	distance := int64(int32(tcpPkg.Seq - sb.expectedSeq))
	if distance < 0 {
		// 重传的段, 可能同时携带了新数据
		if -distance >= int64(len(payload)) {
			slog.Debug("TCPBuffer.AddTCP-duplicate package, seq:%v, expectedSeq:%v",
				tcpPkg.Seq, sb.expectedSeq)
			return
		}
		payload = payload[-distance:]
		distance = 0
	} else if !validPackage(sb.expectedSeq, MaxWindowSize, tcpPkg.Seq) {
		slog.Warn("TCPBuffer.AddTCP-discard packets outside the sliding window, seq:%v, expectedSeq:%v",
			tcpPkg.Seq, sb.expectedSeq)
		return
	}

	sb.addPending(sb.nextOffset+uint64(distance), payload)
	sb.flush()

	if sb.pendingSize > MaxPendingSize {
		slog.Error("TCPBuffer.AddTCP-some packets were not captured, give up this connection, "+
			"expectedSeq:%v, pendingSize:%v", sb.expectedSeq, sb.pendingSize)
		sb.Close()
	}
}

func (sb *TCPBuffer) addPending(offset uint64, payload []byte) {
	if ele := sb.List.Get(offset); ele != nil {
		old := ele.Value.([]byte)
		if len(old) >= len(payload) {
			return
		}
		sb.pendingSize -= len(old)
	}
	sb.List.Set(offset, payload)
	sb.pendingSize += len(payload)
}

// flush 将从 nextOffset 开始的连续数据写入 dataChannel
func (sb *TCPBuffer) flush() {
	for ele := sb.List.Front(); ele != nil; ele = sb.List.Front() {
		offset := ele.Key().(uint64)
		if offset > sb.nextOffset {
			// 存在空洞
			return
		}
		data := ele.Value.([]byte)
		sb.List.RemoveElement(ele)
		sb.pendingSize -= len(data)

		// 去掉与已交付数据重叠的部分
		overlap := sb.nextOffset - offset
		if overlap >= uint64(len(data)) {
			continue
		}
		data = data[overlap:]

		select {
		case sb.dataChannel <- data:
		case <-sb.closeChan:
			return
		}
		sb.nextOffset += uint64(len(data))
		sb.expectedSeq += uint32(len(data))
	}
}

// validPackage checks if a packet sequence number falls within the valid window
// considering 32-bit unsigned integer wrap-around.
func validPackage(expectedSeq uint32, maxWindowSize uint32, pkgSeq uint32) bool {
	return pkgSeq-expectedSeq <= maxWindowSize
}
