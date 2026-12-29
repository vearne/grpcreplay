package plugin

import (
	"context"
	"fmt"
	"github.com/fullstorydev/grpcurl"
	"github.com/jhump/protoreflect/desc" // nolint: staticcheck
	"github.com/patrickmn/go-cache"
	"github.com/vearne/grpcreplay/http2"
	"github.com/vearne/grpcreplay/protocol"
	slog "github.com/vearne/simplelog"
	"google.golang.org/grpc"
	"os"
	"strings"
	"sync"
	"time"
)

type DescSrcWrapper struct {
	descSource grpcurl.DescriptorSource
	innerCache *cache.Cache
}

func NewDescSrcWrapper(descSource grpcurl.DescriptorSource) *DescSrcWrapper {
	var s DescSrcWrapper
	s.descSource = descSource
	s.innerCache = cache.New(cache.NoExpiration, cache.NoExpiration)
	return &s
}

func (s *DescSrcWrapper) ListServices() ([]string, error) {
	if value, exist := s.innerCache.Get("ListServices"); exist {
		return (value).([]string), nil
	}

	itemList, err := s.descSource.ListServices()
	if err != nil {
		return nil, err
	}

	s.innerCache.Set("ListServices", itemList, cache.NoExpiration)
	return itemList, nil
}

func (s *DescSrcWrapper) FindSymbol(fullyQualifiedName string) (desc.Descriptor, error) {
	key := "fullyQualifiedName:" + fullyQualifiedName

	if value, exist := s.innerCache.Get(key); exist {
		return (value).(desc.Descriptor), nil
	}

	descriptor, err := s.descSource.FindSymbol(fullyQualifiedName)
	if err != nil {
		return nil, err
	}

	s.innerCache.Set(key, descriptor, cache.NoExpiration)
	return descriptor, nil
}

func (s *DescSrcWrapper) AllExtensionsForType(typeName string) ([]*desc.FieldDescriptor, error) {
	key := "AllExtensionsForType:" + typeName

	if value, exist := s.innerCache.Get(key); exist {
		return (value).([]*desc.FieldDescriptor), nil
	}

	descriptors, err := s.descSource.AllExtensionsForType(typeName)
	if err != nil {
		return nil, err
	}

	s.innerCache.Set(key, descriptors, cache.NoExpiration)
	return descriptors, nil
}

type GRPCOutput struct {
	descSource grpcurl.DescriptorSource
	msgChannel chan *protocol.Message
	wg         sync.WaitGroup
}

func NewGRPCOutput(addr string, workerNum int, timeout time.Duration, finder http2.PBFinder) *GRPCOutput {
	var o GRPCOutput

	// 通过反射获取接口定义
	o.descSource = NewDescSrcWrapper(finder.GetDescriptorSource())
	o.msgChannel = make(chan *protocol.Message, 100)

	for i := 0; i < workerNum; i++ {
		worker := NewGrpcWorker(addr, timeout, o.msgChannel, o.descSource)
		o.wg.Add(1)
		go func() {
			defer o.wg.Done()
			worker.execute()
		}()
	}

	slog.Info("create grpc output, addr:%v", addr)
	return &o
}

// Close 等待已写入的消息全部重放完毕。调用之后不能再调用 Write
func (o *GRPCOutput) Close() error {
	close(o.msgChannel)
	o.wg.Wait()
	return nil
}

func (o *GRPCOutput) Write(msg *protocol.Message) (err error) {
	o.msgChannel <- msg
	return nil
}

func convertHeader(msg *protocol.Message) (headers []string) {
	headers = make([]string, 0, len(msg.Request.Headers))
	for key, value := range msg.Request.Headers {
		if !IsPseudo(key) {
			headers = append(headers, key+":"+value)
		}
	}
	return headers
}

func IsPseudo(key string) bool {
	return strings.HasPrefix(key, ":")
}

type GrpcWorker struct {
	msgChannel chan *protocol.Message
	descSource grpcurl.DescriptorSource
	cc         *grpc.ClientConn
	timeout    time.Duration
}

func NewGrpcWorker(addr string, timeout time.Duration, msgChannel chan *protocol.Message, descSource grpcurl.DescriptorSource) *GrpcWorker {
	var err error
	var w GrpcWorker
	w.msgChannel = msgChannel
	w.descSource = descSource
	w.timeout = timeout

	w.cc, err = grpcurl.BlockingDial(context.Background(), "tcp", addr, nil)
	if err != nil {
		slog.Fatal("grpcurl.BlockingDial :%v", err)
	}

	return &w
}

func (w *GrpcWorker) execute() {
	defer w.cc.Close()
	for msg := range w.msgChannel {
		err := w.Call(msg)
		if err != nil {
			slog.Error("Call, message:%v, error:%v", msg.Method, err)
		}
	}
}

func (w *GrpcWorker) Call(msg *protocol.Message) (err error) {
	if len(msg.Method) <= 0 || msg.Request == nil {
		slog.Error("invalid msg:%v", msg)
		return fmt.Errorf("invalid msg:%v", msg)
	}

	in := strings.NewReader(msg.Request.Body)

	slog.Debug("Request:%v", msg.Request.Body)
	// if not verbose output, then also include record delimiters
	// between each message, so output could potentially be piped
	// to another grpcurl process
	options := grpcurl.FormatOptions{
		EmitJSONDefaultFields: false,
		IncludeTextSeparator:  true,
		AllowUnknownFields:    false,
	}
	rf, formatter, err := grpcurl.RequestParserAndFormatter(grpcurl.FormatJSON, w.descSource, in, options)
	if err != nil {
		return fmt.Errorf("grpcurl.RequestParserAndFormatter:%w", err)
	}

	h := &grpcurl.DefaultEventHandler{
		Out:            os.Stdout,
		Formatter:      formatter,
		VerbosityLevel: 0,
	}

	symbol := msg.Method
	// /proto.SearchService/Search  ->  proto.SearchService/Search
	if strings.HasPrefix(msg.Method, "/") {
		symbol = symbol[1:]
	}

	headers := convertHeader(msg)
	ctx, cancel := context.WithTimeout(context.Background(), w.timeout)
	defer cancel()
	err = grpcurl.InvokeRPC(ctx, w.descSource, w.cc, symbol, headers, h, rf.Next)
	if err != nil {
		return err
	}
	// 调用失败时，InvokeRPC 不会返回 error，而是将状态记录在 handler 中
	return h.Status.Err()
}
