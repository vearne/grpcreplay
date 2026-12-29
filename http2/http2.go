package http2

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/vearne/grpcreplay/protocol"
	"github.com/vearne/grpcreplay/util"
	slog "github.com/vearne/simplelog"
	"golang.org/x/net/http2/hpack"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"io"
	"math"
	"strings"
	"sync"
	"time"
)

var (
	WaitDefaultDuration = 1 * time.Second
)

const (
	PseudoHeaderPath = ":path"
	// gRPC 消息头: 压缩标记(1) + 长度(4)
	grpcHeaderSize = 5
)

var errInvalidPadding = errors.New("invalid padding length")

const (
	// http://http2.github.io/http2-spec/#SettingValues
	http2initialHeaderTableSize = 4096
)

const (
	PrefaceEarly = "FOO * HTTP/2.0\r\n\r\nBA\r\n\r\n"
	PrefaceSTD   = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
)

const (
	FrameTypeData         = 0x0
	FrameTypeHeader       = 0x1
	FrameTypePriority     = 0x2
	FrameTypeRSTStream    = 0x3
	FrameTypeSetting      = 0x4
	FrameTypePushPromise  = 0x5
	FrameTypePing         = 0x6
	FrameTypeGoAway       = 0x7
	FrameTypeWindowUpdate = 0x8
	FrameTypeContinuation = 0x9
)

var FrameTypeStr map[uint8]string

func init() {
	FrameTypeStr = make(map[uint8]string)
	FrameTypeStr[FrameTypeData] = "FrameData"
	FrameTypeStr[FrameTypeHeader] = "FrameHeader"
	FrameTypeStr[FrameTypePriority] = "FramePriority"
	FrameTypeStr[FrameTypeRSTStream] = "FrameRSTStream"
	FrameTypeStr[FrameTypeSetting] = "FrameSetting"
	FrameTypeStr[FrameTypePushPromise] = "FramePushPromise"
	FrameTypeStr[FrameTypePing] = "FramePing"
	FrameTypeStr[FrameTypeGoAway] = "FrameGoAway"
	FrameTypeStr[FrameTypeWindowUpdate] = "FrameWindowUpdate"
	FrameTypeStr[FrameTypeContinuation] = "FrameContinuation"
}

func GetFrameType(t uint8) string {
	name, ok := FrameTypeStr[t]
	if ok {
		return name
	}
	return "UNKNOW"
}

// A SettingID is an HTTP/2 setting as defined in
// http://http2.github.io/http2-spec/#iana-settings
type http2SettingID uint16

const (
	http2SettingHeaderTableSize      http2SettingID = 0x1
	http2SettingEnablePush           http2SettingID = 0x2
	http2SettingMaxConcurrentStreams http2SettingID = 0x3
	http2SettingInitialWindowSize    http2SettingID = 0x4
	http2SettingMaxFrameSize         http2SettingID = 0x5
	http2SettingMaxHeaderListSize    http2SettingID = 0x6
)

var http2settingName = map[http2SettingID]string{
	http2SettingHeaderTableSize:      "HEADER_TABLE_SIZE",
	http2SettingEnablePush:           "ENABLE_PUSH",
	http2SettingMaxConcurrentStreams: "MAX_CONCURRENT_STREAMS",
	http2SettingInitialWindowSize:    "INITIAL_WINDOW_SIZE",
	http2SettingMaxFrameSize:         "MAX_FRAME_SIZE",
	http2SettingMaxHeaderListSize:    "MAX_HEADER_LIST_SIZE",
}

func (s http2SettingID) String() string {
	if v, ok := http2settingName[s]; ok {
		return v
	}
	return fmt.Sprintf("UNKNOWN_SETTING_%d", uint16(s))
}

// Setting is a setting parameter: which setting it is, and its value.
type http2Setting struct {
	// ID is which setting is being set.
	// See http://http2.github.io/http2-spec/#SettingValues
	ID http2SettingID

	// Val is the value.
	Val uint32
}

func (s http2Setting) String() string {
	return fmt.Sprintf("[%v = %d]", s.ID, s.Val)
}

// http2 connection context
type Http2Conn struct {
	DirectConn DirectConn

	// ###### for input ######
	Input *MessageParser
	// ###### for output ######
	Output *MessageParser

	Processor      *Processor
	RecordResponse bool

	// 只保存尚未结束的 stream
	mu         sync.Mutex
	streams    map[uint32]*Stream
	maxInputID uint32 // 已经收到过的请求的最大 StreamID
}

// MessageParser 保存一个方向上的解析状态，只会被一个 goroutine 使用
type MessageParser struct {
	TCPBuffer     *TCPBuffer
	HeaderDecoder *hpack.Decoder

	// 尚未结束的 header block (HEADERS + CONTINUATION...)
	headerBlock     []byte
	headerStreamID  uint32
	headerEndStream bool
	headerPending   bool
}

func NewMessageParser(maxDynamicTableSize uint32) *MessageParser {
	var p MessageParser
	p.HeaderDecoder = hpack.NewDecoder(maxDynamicTableSize, nil)
	// 动态表的实际大小由编码方在 header block 中通知。
	// 我们只是旁观者，对端是否允许该大小由通信双方保证，这里不做限制。
	p.HeaderDecoder.SetAllowedMaxDynamicTableSize(math.MaxUint32)
	p.TCPBuffer = NewTCPBuffer()
	return &p
}

func NewHttp2Conn(conn DirectConn, maxDynamicTableSize uint32, p *Processor) *Http2Conn {
	var hc Http2Conn
	hc.DirectConn = conn
	hc.Input = NewMessageParser(maxDynamicTableSize)
	hc.Output = NewMessageParser(maxDynamicTableSize)
	hc.streams = make(map[uint32]*Stream)
	hc.Processor = p
	hc.RecordResponse = p.RecordResponse

	slog.Info("create Http2Conn, MaxDynamicTableSize:%v", maxDynamicTableSize)

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		hc.DealInput()
	}()
	if hc.RecordResponse {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			hc.DealOutput()
		}()
	}
	return &hc
}

// Close 通知解析 goroutine 在处理完已收到的数据后退出，可以重复调用
func (hc *Http2Conn) Close() {
	hc.Input.TCPBuffer.Close()
	hc.Output.TCPBuffer.Close()
}

func (hc *Http2Conn) DealOutput() {
	dc := hc.DirectConn.Reverse()
	hc.deal(dc, hc.Output.TCPBuffer, false)
}

func (hc *Http2Conn) DealInput() {
	// client 发送的第一段数据必须是 connection preface
	preface := make([]byte, ConnectionPrefaceSize)
	_, err := io.ReadFull(hc.Input.TCPBuffer, preface)
	if err != nil || !IsConnPreface(preface) {
		slog.Warn("Http2Conn.DealInput, not a HTTP/2 connection, Connection:%v, error:%v",
			hc.DirectConn.String(), err)
		hc.Close()
		return
	}
	hc.deal(hc.DirectConn, hc.Input.TCPBuffer, true)
}

// deal 逐帧读取并处理一个方向上的数据，直到连接关闭或发生不可恢复的错误
func (hc *Http2Conn) deal(dc DirectConn, reader io.Reader, inputFlag bool) {
	slog.Debug("[start]Http2Conn.deal, Connection:%v", dc.String())
	// 任一方向无法继续解析时，整个连接都不再有意义。
	// 同时避免无人读取的 TCPBuffer 阻塞 Processor。
	defer hc.Close()

	for {
		fb, err := readFrame(reader, dc, inputFlag)
		if err == io.EOF {
			break
		}
		if err != nil {
			slog.Warn("Http2Conn.deal, Connection:%v, readFrame:%v", dc.String(), err)
			break
		}
		slog.Debug("Connection:%v,  FrameType:%v,  streamID:%v, len(payload):%v",
			dc.String(), GetFrameType(fb.Type), fb.StreamID, fb.Length)

		if err = hc.ProcessFrame(fb); err != nil {
			slog.Error("Http2Conn.deal, give up this connection, Connection:%v, error:%v", dc.String(), err)
			break
		}
	}
	slog.Debug("[end]Http2Conn.deal, Connection:%v", dc.String())
}

func readFrame(reader io.Reader, dc DirectConn, inputFlag bool) (*FrameBase, error) {
	buf := make([]byte, HeaderSize)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return nil, err
	}
	fb, err := ParseFrameBase(buf, dc, inputFlag)
	if err != nil {
		return nil, err
	}
	fb.Payload = make([]byte, fb.Length)
	if _, err = io.ReadFull(reader, fb.Payload); err != nil {
		return nil, fmt.Errorf("incomplete frame:%w", err)
	}
	return fb, nil
}

// ProcessFrame 处理一帧。返回 error 表示该连接后续的数据都无法再被正确解析。
func (hc *Http2Conn) ProcessFrame(f *FrameBase) error {
	slog.Debug("[ProcessFrame]: Connection:%v, StreamID:%v, %v",
		f.DirectConn.String(), f.StreamID, GetFrameType(f.Type))

	switch f.Type {
	case FrameTypeData:
		// parse data
		hc.processFrameData(f)
	case FrameTypeHeader:
		// parse header
		return hc.processFrameHeader(f)
	case FrameTypeContinuation:
		return hc.processFrameContinuation(f)
	case FrameTypeRSTStream:
		// close stream
		hc.removeStream(f.StreamID)
	default:
		// GOAWAY 之后，已经发出的请求仍会继续完成，连接的清理由 TCP 状态机负责
		// ignore the frame
		slog.Debug("ignore Frame:%v", GetFrameType(f.Type))
	}
	return nil
}

func (hc *Http2Conn) getStream(streamID uint32) *Stream {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	return hc.streams[streamID]
}

func (hc *Http2Conn) removeStream(streamID uint32) {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	delete(hc.streams, streamID)
}

// openStream 返回 HEADERS 帧对应的 stream，必要时创建。
// 如果 stream 已经结束(比如被 RST_STREAM 重置)，返回 nil。
func (hc *Http2Conn) openStream(streamID uint32, inputFlag bool) *Stream {
	hc.mu.Lock()
	defer hc.mu.Unlock()

	stream, ok := hc.streams[streamID]
	// client 使用的 StreamID 是递增的
	if !ok && streamID > hc.maxInputID {
		stream = NewStream(streamID, hc.RecordResponse)
		hc.streams[streamID] = stream
	}
	if inputFlag && streamID > hc.maxInputID {
		hc.maxInputID = streamID
	}
	return stream
}

func (hc *Http2Conn) parser(inputFlag bool) *MessageParser {
	if inputFlag {
		return hc.Input
	}
	return hc.Output
}

func (hc *Http2Conn) processFrameData(f *FrameBase) {
	stream := hc.getStream(f.StreamID)
	if stream == nil {
		slog.Debug("processFrameData, stream:%v has been closed", f.StreamID)
		return
	}

	fd, err := ParseFrameData(f)
	if err != nil {
		slog.Error("ParseFrameData:%v", err)
		return
	}
	slog.Debug("processFrameData, Stream:%v, Padded:%v, PadLength:%v, EndStream:%v, len(fd.Data):%v",
		f.StreamID, fd.Padded, fd.PadLength, fd.EndStream, len(fd.Data))

	// 一条 gRPC 消息可能被拆分到多个 DATA 帧中，这里只累积原始数据，stream 结束时再解析
	item := stream.item(f.InputFlag)
	if _, err = item.DataBuf.Write(fd.Data); err != nil {
		slog.Error("processFrameData, write error:%v", err)
	}
	if fd.EndStream {
		hc.endStream(stream, f.InputFlag)
	}
}

func (hc *Http2Conn) processFrameHeader(f *FrameBase) error {
	fh, err := ParseFrameHeader(f)
	if err != nil {
		return fmt.Errorf("ParseFrameHeader:%w", err)
	}
	slog.Debug("Connection:%v, stream:%v, EndHeader:%v, EndStream:%v",
		f.DirectConn.String(), f.StreamID, fh.EndHeader, fh.EndStream)

	parser := hc.parser(f.InputFlag)
	parser.headerBlock = append(parser.headerBlock[:0], fh.HeaderBlockFragment...)
	parser.headerStreamID = f.StreamID
	parser.headerEndStream = fh.EndStream
	parser.headerPending = true
	if fh.EndHeader {
		return hc.finishHeaderBlock(parser, f.InputFlag)
	}
	return nil
}

func (hc *Http2Conn) processFrameContinuation(f *FrameBase) error {
	fc, err := ParseFrameContinuation(f)
	if err != nil {
		return fmt.Errorf("ParseFrameContinuation:%w", err)
	}

	parser := hc.parser(f.InputFlag)
	if !parser.headerPending || parser.headerStreamID != f.StreamID {
		return fmt.Errorf("unexpected CONTINUATION, streamID:%v", f.StreamID)
	}
	parser.headerBlock = append(parser.headerBlock, fc.HeaderBlockFragment...)
	if fc.EndHeader {
		return hc.finishHeaderBlock(parser, f.InputFlag)
	}
	return nil
}

// finishHeaderBlock 解码一个完整的 header block
func (hc *Http2Conn) finishHeaderBlock(parser *MessageParser, inputFlag bool) error {
	parser.headerPending = false
	// 即使 stream 已经结束也必须解码，否则动态表会与编码方不一致
	fields, err := parser.HeaderDecoder.DecodeFull(parser.headerBlock)
	if err != nil {
		return fmt.Errorf("decode header block, streamID:%v, error:%w", parser.headerStreamID, err)
	}

	stream := hc.openStream(parser.headerStreamID, inputFlag)
	if stream == nil {
		slog.Debug("finishHeaderBlock, stream:%v has been closed", parser.headerStreamID)
		return nil
	}
	item := stream.item(inputFlag)
	for _, field := range fields {
		item.Headers.Store(field.Name, field.Value)
		slog.Debug("%v", field.String())
	}
	if parser.headerEndStream {
		hc.endStream(stream, inputFlag)
	}
	return nil
}

// endStream 在 stream 的一个方向结束时被调用
func (hc *Http2Conn) endStream(stream *Stream, inputFlag bool) {
	if inputFlag {
		stream.requestDone()
		if !hc.RecordResponse {
			hc.FinishStream(stream)
		}
		return
	}
	// 请求和响应由不同的 goroutine 处理，等待请求处理完
	WaitTimeout(stream.done, WaitDefaultDuration)
	hc.FinishStream(stream)
}

func (hc *Http2Conn) FinishStream(stream *Stream) {
	slog.Debug("FinishStream, streamId:%v", stream.StreamID)
	hc.removeStream(stream.StreamID)
	pMsg, pErr := stream.toMsg(hc.Processor.Finder)
	if pErr == nil {
		hc.Processor.OutputChan <- pMsg
	} else {
		slog.Warn("stream.toMsg, streamID:%v, error:%v", stream.StreamID, pErr)
	}
}

type Stream struct {
	StreamID       uint32
	RecordResponse bool
	Request        *HTTPItem
	Response       *HTTPItem
	// 请求接收完毕后被关闭
	done     chan struct{}
	doneOnce sync.Once
}

type HTTPItem struct {
	Headers *sync.Map                 `json:"headers"`
	DataBuf *util.GoroutineSafeBuffer `json:"-"`
}

// NewHTTPItem creates and initializes a new HTTPItem with default values and thread-safe buffers.
func NewHTTPItem() *HTTPItem {
	var item HTTPItem
	item.Headers = &sync.Map{}
	item.DataBuf = util.NewGoroutineSafeBuffer()
	return &item
}

func NewStream(streamID uint32, recordResponse bool) *Stream {
	var s Stream
	s.StreamID = streamID
	s.RecordResponse = recordResponse
	s.Request = NewHTTPItem()
	if recordResponse {
		s.Response = NewHTTPItem()
	}
	s.done = make(chan struct{})
	return &s
}

func (s *Stream) item(inputFlag bool) *HTTPItem {
	if inputFlag {
		return s.Request
	}
	return s.Response
}

func (s *Stream) requestDone() {
	s.doneOnce.Do(func() {
		close(s.done)
	})
}

func (s *Stream) toMsg(finder PBFinder) (*protocol.Message, error) {
	method := strings.TrimSpace(getMethod(s.Request.Headers))
	if len(method) <= 0 {
		slog.Error("method is empty, this is illegal")
		return nil, errors.New("method is empty")
	}
	if strings.Contains(method, "grpc.reflection") {
		return nil, errors.New("method is grpc.reflection")
	}

	var msg protocol.Message
	var dataType *MethodInputOutput
	id := uuid.Must(uuid.NewUUID())
	msg.Meta.Version = 2
	msg.Meta.UUID = id.String()
	msg.Meta.Timestamp = time.Now().UnixNano()
	msg.Meta.ContainResponse = s.RecordResponse
	msg.Method = method

	// 1. ###### request ######
	msg.Request = &protocol.MsgItem{}
	msg.Request.Headers = toNormalMap(s.Request.Headers)
	codecType := getCodecType(msg.Request.Headers)
	body, err := decodeGRPCBody(s.Request.DataBuf.Bytes())
	if err != nil {
		slog.Error("decodeGRPCBody, request, method:%v, error:%v", method, err)
		return nil, err
	}

	if codecType == CodecProtobuf { // Note: Temporarily only handle the case where the encoding method is Protobuf
		dataType, err = finder.Get(msg.Method)
		if err != nil {
			slog.Error("finder.Get, method:%v, error:%v", method, err)
			return nil, err
		}
		msg.Request.Body, err = changeToJsonStr(dataType.InType, body)
		if err != nil {
			slog.Error("changeToJsonStr, method:%v, error:%v", method, err)
			return nil, err
		}
	} else {
		msg.Request.Body = string(body)
	}
	// 2. ###### response ######
	if s.RecordResponse {
		msg.Response = &protocol.MsgItem{}
		msg.Response.Headers = toNormalMap(s.Response.Headers)
		codecType = getCodecType(msg.Response.Headers)
		body, err = decodeGRPCBody(s.Response.DataBuf.Bytes())
		if err != nil {
			slog.Error("decodeGRPCBody, response, method:%v, error:%v", method, err)
			return nil, err
		}

		if codecType == CodecProtobuf { // Note: Temporarily only handle the case where the encoding method is Protobuf
			dataType, err = finder.Get(msg.Method)
			if err != nil {
				slog.Error("finder.Get, method:%v, error:%v", method, err)
				return nil, err
			}
			msg.Response.Body, err = changeToJsonStr(dataType.OutType, body)
			if err != nil {
				slog.Error("changeToJsonStr, method:%v, error:%v", method, err)
				return nil, err
			}
		} else {
			msg.Response.Body = string(body)
		}
	}

	return &msg, nil
}

func getMethod(m *sync.Map) string {
	var method string
	m.Range(func(key, value any) bool {
		if key == PseudoHeaderPath {
			method = value.(string)
		}
		return true
	})
	return method
}

func toNormalMap(m *sync.Map) map[string]string {
	result := make(map[string]string)
	m.Range(func(key, value any) bool {
		k := key.(string)
		v := value.(string)
		result[k] = v
		return true
	})
	return result
}

func changeToJsonStr(pbMsg proto.Message, data []byte) (string, error) {
	err := proto.Unmarshal(data, pbMsg)
	if err != nil {
		return "", err
	}

	result, err := protojson.Marshal(pbMsg)
	if err != nil {
		return "", err
	}
	return string(result), nil
}

// Frame Header
type FrameBase struct {
	DirectConn DirectConn
	// input or output ?
	InputFlag bool

	StreamID uint32
	Type     uint8
	Flags    uint8
	Length   uint32
	Payload  []byte
}

func ParseFrameBase(b []byte, dc DirectConn, inputFlag bool) (*FrameBase, error) {
	reader := bytes.NewReader(b)
	var fb FrameBase
	var tmp uint8
	var err error
	// Length(24)
	for i := 0; i < LengthSize; i++ {
		err = binary.Read(reader, binary.BigEndian, &tmp)
		if err != nil {
			return nil, err
		}
		fb.Length = fb.Length*256 + uint32(tmp)
	}
	// Type(8)
	err = binary.Read(reader, binary.BigEndian, &fb.Type)
	if err != nil {
		return nil, err
	}
	// Flags(8)
	err = binary.Read(reader, binary.BigEndian, &fb.Flags)
	if err != nil {
		return nil, err
	}
	// Stream Identifier(31)
	err = binary.Read(reader, binary.BigEndian, &fb.StreamID)
	if err != nil {
		return nil, err
	}

	// 最高位是保留位
	fb.StreamID &= 0x7fffffff

	if fb.Length+HeaderSize <= uint32(len(b)) {
		fb.Payload = b[HeaderSize : HeaderSize+fb.Length]
	} else {
		fb.Payload = b[HeaderSize:]
	}
	// Mark the direction
	fb.DirectConn = dc
	fb.InputFlag = inputFlag
	return &fb, nil
}

func ParseFrameSetting(f *FrameBase) (*FrameSetting, error) {
	var fs FrameSetting
	fs.settings = make([]http2Setting, 0)

	var err error
	var identifier uint16
	var value uint32
	// basic info
	fs.fb = f

	fs.Ack = f.Flags&0x1 != 0
	reader := bytes.NewReader(f.Payload)
	// All parameters are optional
	for reader.Len() > 0 {
		err = binary.Read(reader, binary.BigEndian, &identifier)
		if err != nil {
			return nil, err
		}
		err = binary.Read(reader, binary.BigEndian, &value)
		if err != nil {
			return nil, err
		}
		switch http2SettingID(identifier) {
		case http2SettingHeaderTableSize:
			fs.settings = append(fs.settings, http2Setting{ID: http2SettingHeaderTableSize, Val: value})
		default:
			slog.Debug("ignore:%v", http2SettingID(identifier))
		}
	}
	return &fs, nil
}

func ParseFrameHeader(f *FrameBase) (*FrameHeader, error) {
	var fh FrameHeader
	// basic info
	fh.fb = f

	fh.EndStream = f.Flags&0x1 != 0
	fh.EndHeader = f.Flags&0x4 != 0
	fh.Padded = f.Flags&0x8 != 0
	fh.Priority = f.Flags&0x20 != 0

	// ----Frame Payload----
	start := 0
	// Pad Length(optional)
	if fh.Padded {
		start += 1

		reader := bytes.NewReader(f.Payload)
		//binary.BigEndian
		err := binary.Read(reader, binary.BigEndian, &fh.PadLength)
		if err != nil {
			return nil, err
		}
	}
	// E/Stream Dependency/Weight (optional)
	if fh.Priority {
		start += 5
	}

	// HeaderBlockFragment
	end := len(f.Payload) - int(fh.PadLength)
	if start > end {
		return nil, errInvalidPadding
	}
	fh.HeaderBlockFragment = f.Payload[start:end]
	slog.Debug("Padded:%v, len(f.Payload):%v, PadLength:%v, len(HeaderBlockFragment):%v",
		fh.Padded, len(f.Payload), fh.PadLength, len(fh.HeaderBlockFragment))
	return &fh, nil
}

func ParseFrameData(f *FrameBase) (*FrameData, error) {
	var fh FrameData
	var err error

	// basic info
	fh.fb = f

	fh.EndStream = f.Flags&0x1 != 0
	fh.Padded = f.Flags&0x8 != 0

	start := 0
	// Pad Length(optional)
	if fh.Padded {
		start += 1

		reader := bytes.NewReader(f.Payload)
		//binary.BigEndian
		err = binary.Read(reader, binary.BigEndian, &fh.PadLength)
		if err != nil {
			return nil, err
		}
	}
	end := len(f.Payload) - int(fh.PadLength)
	if start > end {
		return nil, errInvalidPadding
	}
	fh.Data = f.Payload[start:end]
	return &fh, nil
}

func ParseFrameContinuation(f *FrameBase) (*FrameContinuation, error) {
	var fc FrameContinuation
	// basic info
	fc.fb = f

	fc.EndHeader = f.Flags&0x4 != 0

	fc.HeaderBlockFragment = f.Payload
	return &fc, nil
}

type FrameSetting struct {
	fb  *FrameBase
	Ack bool
	// Frame Payload
	settings []http2Setting
}

type FrameData struct {
	fb        *FrameBase
	EndStream bool
	Padded    bool
	// Frame Payload
	PadLength uint8
	Data      []byte
}

// ParseGRPCMessage 从 data 中解析出第一条 gRPC 消息，并返回剩余的数据
func ParseGRPCMessage(data []byte) (gm *GRPCMessage, rest []byte, err error) {
	if len(data) < grpcHeaderSize {
		return nil, nil, fmt.Errorf("incomplete gRPC message header, length:%v", len(data))
	}
	gm = &GRPCMessage{
		PayloadFormat: payloadFormat(data[0]),
		Length:        binary.BigEndian.Uint32(data[1:grpcHeaderSize]),
	}
	data = data[grpcHeaderSize:]
	if uint64(len(data)) < uint64(gm.Length) {
		return nil, nil, fmt.Errorf("incomplete gRPC message, expect:%v, actual:%v", gm.Length, len(data))
	}
	gm.EncodedMessage = data[:gm.Length]
	return gm, data[gm.Length:], nil
}

// decodeGRPCBody 去掉 gRPC 消息头，并在必要时解压
func decodeGRPCBody(data []byte) ([]byte, error) {
	var body []byte
	for len(data) > 0 {
		gm, rest, err := ParseGRPCMessage(data)
		if err != nil {
			return nil, err
		}
		payload := gm.EncodedMessage
		if gm.PayloadFormat == compressionMade {
			// only support gzip
			if payload, err = gunzip(payload); err != nil {
				return nil, fmt.Errorf("gunzip:%w", err)
			}
		}
		body = append(body, payload...)
		data = rest
	}
	return body, nil
}

func gunzip(data []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

type GRPCMessage struct {
	// ------ complete gRPC Message------
	// https://github.com/grpc/grpc-go/blob/master/Documentation/encoding.md
	//	gRPC lets you use encoders other than Protobuf.
	//  gRPC is compatible with JSON, Thrift, Avro, Flatbuffers, Cap’n Proto, and even raw bytes!
	/*
				+--------------------+
				|  payloadFormat(8)  |
				+--------------------+------------------------------------------+
				|                          length(32)                           |
				+---------------------------------------------------------------+
				|                        encodedMessage(*)                  ... |
				+---------------------------------------------------------------+
			   payloadFormat: compressed or not?
		       encodedMessage: Protobuf,JSON,Thrift,etc.
	*/
	PayloadFormat  payloadFormat
	Length         uint32
	EncodedMessage []byte
}

type FrameHeader struct {
	fb        *FrameBase
	EndStream bool
	EndHeader bool
	Padded    bool
	// I don't care
	Priority bool
	// Frame Payload
	PadLength           uint8
	HeaderBlockFragment []byte
}

type FrameContinuation struct {
	fb                  *FrameBase
	EndHeader           bool
	HeaderBlockFragment []byte
}

func WaitTimeout(ch chan struct{}, duration time.Duration) {
	select {
	case <-ch:
		slog.Debug("input processed")
	case <-time.After(duration):
		slog.Warn("wait input processed, timeout")
	}
}
