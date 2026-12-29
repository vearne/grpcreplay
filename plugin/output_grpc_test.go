package plugin

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/vearne/grpcreplay/http2"
	"github.com/vearne/grpcreplay/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// startServer 启动一个可以处理任意方法的 gRPC 服务
func startServer(t *testing.T, finder http2.PBFinder, handle func() error) string {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		types, err := finder.Get(method)
		if err != nil {
			return err
		}
		if err = stream.RecvMsg(types.InType); err != nil {
			return err
		}
		if err = handle(); err != nil {
			return err
		}
		return stream.SendMsg(types.OutType)
	}))
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	return lis.Addr().String()
}

func newFinder(t *testing.T) http2.PBFinder {
	t.Chdir("../http2")
	return http2.NewFilePBFinder([]string{"testdata/search.proto"})
}

func TestGrpcWorkerReportsFailure(t *testing.T) {
	finder := newFinder(t)
	var result atomic.Value
	addr := startServer(t, finder, func() error {
		return result.Load().(func() error)()
	})
	worker := NewGrpcWorker(addr, 300*time.Millisecond, nil, NewDescSrcWrapper(finder.GetDescriptorSource()))
	defer worker.cc.Close()

	result.Store(func() error { return nil })
	assert.Nil(t, worker.Call(newMessage("a", 1)))

	result.Store(func() error { return status.Error(codes.Internal, "oops") })
	assert.Equal(t, codes.Internal, status.Code(worker.Call(newMessage("a", 1))))

	// 目标服务没有响应
	result.Store(func() error { time.Sleep(time.Second); return nil })
	assert.Equal(t, codes.DeadlineExceeded, status.Code(worker.Call(newMessage("a", 1))))

	// 消息本身有问题
	invalid := newMessage("a", 1)
	invalid.Request.Body = "{"
	assert.NotNil(t, worker.Call(invalid))
	assert.NotNil(t, worker.Call(&protocol.Message{Method: "/SearchService/CurrentTime"}))
}

func TestGRPCOutputCloseDrainsMessages(t *testing.T) {
	finder := newFinder(t)
	var count atomic.Int32
	addr := startServer(t, finder, func() error {
		time.Sleep(5 * time.Millisecond)
		count.Add(1)
		return nil
	})
	out := NewGRPCOutput(addr, 3, time.Second, finder)
	for i := 0; i < 50; i++ {
		assert.Nil(t, out.Write(newMessage("a", 1)))
	}
	assert.Nil(t, out.Close())
	assert.Equal(t, int32(50), count.Load())
}
