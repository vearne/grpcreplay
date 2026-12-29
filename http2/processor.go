package http2

import (
	fsm "github.com/smallnest/gofsm"
	"github.com/vearne/grpcreplay/protocol"
	slog "github.com/vearne/simplelog"
	"sync"
)

type Processor struct {
	ConnStates      map[DirectConn]*TCPConnectionState
	ConnRepository  map[DirectConn]*Http2Conn
	InputChan       chan *NetPkg
	OutputChan      chan *protocol.Message
	Finder          PBFinder
	RecordResponse  bool
	TCPStateMachine *fsm.StateMachine
	// 所有连接的解析 goroutine
	wg sync.WaitGroup
}

// NewProcessor creates and initializes a new Processor for handling HTTP/2 packet processing and TCP connection state management.
func NewProcessor(input chan *NetPkg, recordResponse bool, finder PBFinder) *Processor {
	var p Processor
	p.ConnStates = make(map[DirectConn]*TCPConnectionState, 100)
	p.ConnRepository = make(map[DirectConn]*Http2Conn, 100)
	p.InputChan = input
	p.OutputChan = make(chan *protocol.Message, 100)
	p.Finder = finder
	p.RecordResponse = recordResponse
	p.TCPStateMachine = InitTCPFSM(&TCPEventProcessor{})
	slog.Info("create new Processor")
	return &p
}

// ProcessTCPPkg 持续处理 InputChan 中的数据包，直到 InputChan 被关闭。
// ConnStates 和 ConnRepository 只在该 goroutine 中访问。
// 退出前会等待所有连接的解析 goroutine 结束，然后关闭 OutputChan。
func (p *Processor) ProcessTCPPkg() {
	// need to handle both inbound and outbound traffic
	for pkg := range p.InputChan {
		p.processPkg(pkg)
	}

	for _, hc := range p.ConnRepository {
		hc.Close()
	}
	p.wg.Wait()
	close(p.OutputChan)
}

func (p *Processor) processPkg(pkg *NetPkg) {
	dc := pkg.DirectConn()
	slog.Debug("Connection:%v, seq:%v, length:%v", dc.String(), pkg.TCP.Seq, len(pkg.TCP.Payload))
	if pkg.Direction == DirOutcoming {
		dc = dc.Reverse()
	}

	ts, exist := p.ConnStates[dc]
	if pkg.Direction == DirIncoming && pkg.TCP.SYN && !pkg.TCP.ACK {
		if exist && ts.clientSeq != pkg.TCP.Seq+1 {
			// 没有看到旧连接的关闭过程，client 就用相同的端口建立了新连接
			slog.Info("connection is reused, DirectConn:%v, state:%v", dc.String(), ts.State)
			p.closeConn(dc)
			exist = false
		}
		if !exist {
			ts = NewTCPConnection(dc)
			p.ConnStates[dc] = ts
			exist = true
		}
	}
	if !exist {
		// 没有看到握手过程的连接，无法解析
		return
	}

	// FIN 可能携带数据，需要先处理数据
	if pkg.TCP.FIN {
		p.processPayload(dc, pkg)
	}
	// try to handling connection status
	if err := p.handleConnectionState(ts, pkg); err != nil {
		slog.Warn("TCPStateMachine.Trigger, %v", err)
	}
	if !pkg.TCP.FIN {
		p.processPayload(dc, pkg)
	}
}

func (p *Processor) processPayload(dc DirectConn, pkg *NetPkg) {
	hc, ok := p.ConnRepository[dc]
	if !ok || len(pkg.TCP.Payload) <= 0 {
		return
	}

	if pkg.Direction == DirIncoming {
		hc.Input.TCPBuffer.AddTCP(pkg.TCP)
	} else if p.RecordResponse {
		hc.Output.TCPBuffer.AddTCP(pkg.TCP)
	}
}

// closeConn 清理连接的所有状态，并通知其解析 goroutine 退出
func (p *Processor) closeConn(dc DirectConn) {
	if hc, ok := p.ConnRepository[dc]; ok {
		hc.Close()
		delete(p.ConnRepository, dc)
	}
	delete(p.ConnStates, dc)
}

func (p *Processor) handleConnectionState(ts *TCPConnectionState, pkg *NetPkg) error {
	slog.Debug("handleConnectionState, [%v], seq:%v, SYN:%v,FIN:%v,ACK:%v,RST:%v",
		ts.dc.String(), pkg.TCP.Seq, pkg.TCP.SYN, pkg.TCP.FIN, pkg.TCP.ACK, pkg.TCP.RST)

	event := getTCPEvent(pkg)
	if len(event) <= 0 {
		return nil
	}
	return p.TCPStateMachine.Trigger(ts.State, event, ts, pkg, p)
}

func getTCPEvent(pkg *NetPkg) string {
	incoming := pkg.Direction == DirIncoming
	tcp := pkg.TCP
	switch {
	case tcp.RST && incoming:
		return EventReceiveRST
	case tcp.RST:
		return EventSendRST
	case tcp.SYN && incoming:
		return EventReceiveSYN
	case tcp.SYN && tcp.ACK:
		return EventSendSYNACK
	case tcp.FIN && incoming:
		return EventReceiveFIN
	case tcp.FIN:
		return EventSendFIN
	case tcp.ACK && incoming:
		return EventReceiveACK
	case tcp.ACK:
		return EventSendACK
	}
	return ""
}

// IsConnPreface checks whether the given payload starts with a valid HTTP/2 connection preface.
func IsConnPreface(payload []byte) bool {
	if len(payload) >= ConnectionPrefaceSize {
		b := payload[0:ConnectionPrefaceSize]
		if string(b) == PrefaceEarly || string(b) == PrefaceSTD {
			return true
		} else {
			return false
		}
	}
	return false
}

func getCodecType(headers map[string]string) int {
	contentType, ok := headers["content-type"]
	if !ok || contentType == "application/grpc" {
		return CodecProtobuf
	} else {
		return CodecOther
	}
}
