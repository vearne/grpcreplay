package plugin

import (
	"errors"
	"fmt"
	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/google/gopacket/pcap"
	psnet "github.com/shirou/gopsutil/v3/net"
	"github.com/vearne/grpcreplay/http2"
	"github.com/vearne/grpcreplay/protocol"
	"github.com/vearne/grpcreplay/util"
	slog "github.com/vearne/simplelog"
	"io"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	snapshotLen int32         = 1024 * 1024
	promiscuous bool          = false
	timeout     time.Duration = 5 * time.Second
	RSTNum                    = 3
)

var errListenerClosed = errors.New("listener has been closed")

type DeviceListener struct {
	device string
	port   int
	//outputChan chan gopacket.Packet
	rawInput *RAWInput

	// 保护 handle，避免关闭之后继续发包
	mu     sync.Mutex
	closed bool
	handle *pcap.Handle
}

func NewDeviceListener(device string, port int, rawInput *RAWInput) *DeviceListener {
	var l DeviceListener
	l.device = device
	l.port = port
	l.rawInput = rawInput
	return &l
}

func (l *DeviceListener) String() string {
	return fmt.Sprintf("device:%v, port:%v", l.device, l.port)
}

// open 打开网卡并设置过滤条件
func (l *DeviceListener) open() error {
	handle, err := pcap.OpenLive(l.device, snapshotLen, promiscuous, timeout)
	if err != nil {
		return err
	}

	var filter = fmt.Sprintf("tcp and port %v", l.port)
	slog.Info("listener:%v, filter:%v", l, filter)
	err = handle.SetBPFFilter(filter)
	if err != nil {
		handle.Close()
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		handle.Close()
		return errListenerClosed
	}
	l.handle = handle
	return nil
}

func (l *DeviceListener) sendRST(pkg *http2.NetPkg, seq uint32) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errListenerClosed
	}
	return SendRST(pkg.Ethernet.DstMAC, pkg.Ethernet.SrcMAC, pkg.IPv4.DstIP, pkg.IPv4.SrcIP,
		pkg.TCP.DstPort, pkg.TCP.SrcPort, seq, l.handle)
}

// listen 持续处理抓到的数据包，直到 handle 被关闭
func (l *DeviceListener) listen() {
	packetSource := gopacket.NewPacketSource(l.handle, l.handle.LinkType())
	for packet := range packetSource.Packets() {
		netPkg, err := http2.ProcessPacket(packet, l.rawInput.ipSet, l.port)
		if err != nil {
			slog.Error("netPkg error:%v", err)
			continue
		}
		conn := netPkg.DirectConn()
		slog.Debug("DeviceListener.listen-connection:%v, Direction:%v",
			&conn, http2.GetDirection(netPkg.Direction))
		// Handle packet based on direction
		switch netPkg.Direction {
		case http2.DirIncoming:
			if l.rawInput.connSet.Has(conn) {
				switch {
				case netPkg.TCP.ACK && netPkg.IPv4 != nil:
					// Batch RST calculations to avoid repeated window calculations
					window := uint32(netPkg.TCP.Window)
					baseSeq := netPkg.TCP.Ack
					for i := 0; i < RSTNum; i++ {
						seq := baseSeq + window*uint32(i)
						slog.Debug("send RST, connection:%v, seq:%v", &conn, seq)
						if err := l.sendRST(netPkg, seq); err != nil {
							slog.Error("SendRST failed, connection:%v, error:%v", &conn, err)
						}
					}
				case netPkg.TCP.SYN:
					slog.Debug("got SYN, connection:%v", &conn)
					l.rawInput.connSet.Remove(conn)
				}
			} else {
				l.rawInput.outputChan <- netPkg
			}
		case http2.DirOutcoming:
			l.rawInput.outputChan <- netPkg
		}
	}
}

func (l *DeviceListener) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	if l.handle != nil {
		l.handle.Close()
	}
}

// RAWInput used for intercepting traffic for given address
type RAWInput struct {
	connSet        *http2.ConnSet
	ipSet          *util.StringSet
	port           int
	outputChan     chan *http2.NetPkg
	listenerList   []*DeviceListener
	Processor      *http2.Processor
	recordResponse bool

	done      chan struct{}
	closeOnce sync.Once
	// Listen 以及所有 listener 的 goroutine
	wg sync.WaitGroup
}

// NewRAWInput constructor for RAWInput. Accepts raw input config as arguments.
func NewRAWInput(address string, recordResponse bool, finder http2.PBFinder) (*RAWInput, error) {
	slog.Debug("address:%q", address)

	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	var i RAWInput
	i.recordResponse = recordResponse
	i.done = make(chan struct{})
	i.connSet = http2.NewConnSet()
	i.port, err = strconv.Atoi(port)
	if err != nil {
		slog.Fatal("RAWInput, port error:%v", port)
	}
	i.ipSet = util.NewStringSet()
	i.outputChan = make(chan *http2.NetPkg, 100)
	i.Processor = http2.NewProcessor(i.outputChan, recordResponse, finder)

	var deviceList []string
	itfStatList, err := psnet.Interfaces()
	if err != nil {
		return nil, err
	}

	// save all local IP addresses to determine the source of the packet later
	for _, itf := range itfStatList {
		if itf.MTU > 0 {
			for _, addr := range itf.Addrs {
				idx := strings.LastIndex(addr.Addr, "/")
				//slog.Debug("addr: %v", addr.Addr[0:idx])
				i.ipSet.Add(addr.Addr[0:idx])
			}
		}
	}

	slog.Info("ipSet:%v", i.ipSet.ToArray())

	host = strings.TrimSpace(host)
	if len(host) <= 0 || host == "0.0.0.0" { // all devices
		for _, itf := range itfStatList {
			if itf.MTU > 0 {
				slog.Debug("interface:%v", itf.Name)
				deviceList = append(deviceList, itf.Name)
			}
		}
	} else {
		for _, itf := range itfStatList {
			if itf.MTU > 0 {
				for _, addr := range itf.Addrs {
					slog.Debug("interface:%v, addr:%v, host:%v", itf.Name, addr.Addr, host)
					if strings.HasPrefix(addr.Addr, host) {
						deviceList = append(deviceList, itf.Name)
					}
				}
			}
		}
	}

	slog.Info("deviceList:%v", deviceList)
	i.listenerList = make([]*DeviceListener, 0)
	for j := 0; j < len(deviceList); j++ {
		i.listenerList = append(i.listenerList, NewDeviceListener(deviceList[j], i.port, &i))
	}

	i.wg.Add(1)
	go func() {
		defer i.wg.Done()
		i.Listen()
	}()
	go i.Processor.ProcessTCPPkg()
	return &i, nil
}

func (i *RAWInput) Listen() {
	slog.Debug("RAWInput.Listen()")
	cons, err := listAllConns(i.port)
	if err != nil {
		slog.Fatal("listAllConns:%v", err)
	}
	i.connSet.AddAll(cons)
	slog.Debug("history connections:%v", i.connSet)
	// start the listener on each network card
	slog.Debug("len(i.listenerList):%v", len(i.listenerList))

	opened := 0
	for _, listener := range i.listenerList {
		// 部分虚拟网卡可能无法打开，不影响其它网卡
		if err = listener.open(); err != nil {
			slog.Error("open device, %v, error:%v", listener, err)
			continue
		}
		opened++
		i.wg.Add(1)
		go func(listener *DeviceListener) {
			defer i.wg.Done()
			listener.listen()
		}(listener)
	}
	if opened <= 0 && !i.isClosed() {
		slog.Fatal("no device can be captured, address port:%v, are you root?", i.port)
	}

	// Until all old connections are exited
	for i.connSet.Size() > 0 {
		select {
		case <-i.done:
			return
		case <-time.After(3 * time.Second):
		}
		cons, err := listAllConns(i.port)
		if err != nil {
			slog.Error("listAllConns:%v", err)
			continue
		}

		// A∩B
		newSet := http2.NewConnSet()
		newSet.AddAll(cons)

		i.connSet.RetainAll(newSet)
		for _, conn := range i.connSet.ToArray() {
			// trigger challenge ack
			// remote -> local
			// src -> dst
			// Fake a packet from local -> remote
			err = SendSYN(IPtoByte(conn.DstAddr.IP), IPtoByte(conn.SrcAddr.IP),
				layers.TCPPort(conn.DstAddr.Port),
				layers.TCPPort(conn.SrcAddr.Port),
				uint32(rand.Intn(100)))
			if err != nil {
				slog.Error("SendSYN, for connection:%v, error:%v", &conn, err)
			}
		}
		slog.Debug("history connections:%v", i.connSet)
	}
	slog.Info("All history connections has exited.")
}

// PluginRead reads meassage from this plugin
func (i *RAWInput) Read() (*protocol.Message, error) {
	msg, ok := <-i.Processor.OutputChan
	if !ok {
		return nil, io.EOF
	}
	return msg, nil
}

func (i *RAWInput) isClosed() bool {
	select {
	case <-i.done:
		return true
	default:
		return false
	}
}

// Close 停止抓包。已经抓到的数据仍会被处理，之后 Read 返回 io.EOF
func (i *RAWInput) Close() error {
	i.closeOnce.Do(func() {
		close(i.done)
		// 关闭 handle 需要等待一次读超时，因此并行执行
		var closing sync.WaitGroup
		for _, listener := range i.listenerList {
			closing.Add(1)
			go func(listener *DeviceListener) {
				defer closing.Done()
				listener.Close()
			}(listener)
		}
		closing.Wait()
		i.wg.Wait()
		// 不会再有新的数据包，Processor 处理完剩余的数据后会关闭 OutputChan
		close(i.outputChan)
	})
	return nil
}

func listAllConns(port int) ([]http2.DirectConn, error) {
	itemList, err := psnet.Connections("tcp4")
	if err != nil {
		return nil, err
	}
	conns := make([]http2.DirectConn, 0)
	for _, item := range itemList {
		if item.Laddr.Port == uint32(port) && item.Status == "ESTABLISHED" {
			var c http2.DirectConn
			c.DstAddr = item.Laddr
			c.SrcAddr = item.Raddr
			conns = append(conns, c)
		}
	}
	return conns, nil
}

func IPtoByte(ipStr string) []byte {
	return net.ParseIP(ipStr).To4()
}
