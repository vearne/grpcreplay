package http2

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
)

// tap 转发一个方向上的数据，并在转发之前把数据交给 Processor
func tap(dst, src net.Conn, observe func(data []byte)) {
	buf := make([]byte, 1400)
	for {
		n, err := src.Read(buf)
		if err != nil {
			dst.Close()
			return
		}
		observe(append([]byte(nil), buf[:n]...))
		if _, err = dst.Write(buf[:n]); err != nil {
			return
		}
	}
}

// startTap 在 client 和 server 之间建立代理，模拟旁路抓包
func startTap(t *testing.T, p *Processor, wg *sync.WaitGroup, firstPort uint16, target string) (string, func()) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err == nil, "listen:%v", err)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for port := firstPort; ; port++ {
			client, err := lis.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				return
			}
			conn := dial(p, port, 4294967000) // 传输过程中序号会回绕
			var mu sync.Mutex
			wg.Add(2)
			go func() {
				defer wg.Done()
				tap(server, client, func(data []byte) {
					mu.Lock()
					defer mu.Unlock()
					conn.client("A", data)
				})
			}()
			go func() {
				defer wg.Done()
				tap(client, server, func(data []byte) {
					mu.Lock()
					defer mu.Unlock()
					conn.server("A", data)
				})
			}()
		}
	}()
	return lis.Addr().String(), func() { lis.Close() }
}

func TestRealGRPCTraffic(t *testing.T) {
	finder := testFinder()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err == nil, "listen:%v", err)
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		types, err := finder.Get(testMethod)
		if err != nil {
			return err
		}
		if err = stream.RecvMsg(types.InType); err != nil {
			return err
		}
		md, _ := metadata.FromIncomingContext(stream.Context())
		reply := fmt.Sprintf(`{"requestId":%q}`, md.Get("call-id")[0])
		if err = protojson.Unmarshal([]byte(reply), types.OutType); err != nil {
			return err
		}
		return stream.SendMsg(types.OutType)
	}))
	go func() { _ = server.Serve(lis) }()
	defer server.Stop()

	p := startProcessor(t, true)
	const clients, calls = 3, 40
	var wg, tapWG sync.WaitGroup
	closers := []func(){server.Stop}
	for c := 0; c < clients; c++ {
		addr, closeTap := startTap(t, p, &tapWG, uint16(20000+c*1000), lis.Addr().String())
		cc, err := grpc.NewClient(addr,
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		must(t, err == nil, "dial:%v", err)
		closers = append(closers, closeTap, func() { cc.Close() })
		for i := 0; i < calls; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := c*1000 + i + 1
				books := strings.TrimSuffix(strings.Repeat(`{"name":"book-x","id":1},`, i*40), ",")
				types, _ := finder.Get(testMethod)
				assert.Nil(t, protojson.Unmarshal(
					[]byte(fmt.Sprintf(`{"requestId":"%d","books":[%s]}`, id, books)), types.InType))
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				// 每次都携带不同的大 header，使动态表不断变化
				ctx = metadata.AppendToOutgoingContext(ctx, "call-id", fmt.Sprint(id),
					"x-big", strings.Repeat(fmt.Sprint(id), i*100))
				assert.Nil(t, cc.Invoke(ctx, testMethod, types.InType, types.OutType))
			}()
		}
	}

	seen := make(map[string]bool)
	for len(seen) < clients*calls {
		msg := recvMsg(t, p)
		id := msg.Request.Headers["call-id"]
		must(t, !seen[id], "duplicate message:%v", id)
		seen[id] = true

		var c, i int
		_, err = fmt.Sscan(id, &c)
		assert.Nil(t, err)
		c, i = c/1000, c%1000-1
		assert.Less(t, c, clients)
		assert.Equal(t, i*40, strings.Count(msg.Request.Body, "book-x"))
		assert.Equal(t, strings.Repeat(id, i*100), msg.Request.Headers["x-big"])
		assert.Contains(t, msg.Response.Body, fmt.Sprintf("%q", id))
		assert.Equal(t, "0", msg.Response.Headers["grpc-status"])
	}
	wg.Wait()
	for _, closeFunc := range closers {
		closeFunc()
	}
	tapWG.Wait()
	stopProcessor(t, p)
}
