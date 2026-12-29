package biz

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vearne/grpcreplay/filter"
	"github.com/vearne/grpcreplay/protocol"
)

type fakeInput struct {
	ch chan *protocol.Message
}

func (in *fakeInput) Read() (*protocol.Message, error) {
	msg, ok := <-in.ch
	if !ok {
		return nil, io.EOF
	}
	return msg, nil
}

func (in *fakeInput) Close() error {
	close(in.ch)
	return nil
}

type fakeOutput struct {
	count  int
	closed bool
}

func (out *fakeOutput) Write(msg *protocol.Message) error {
	if out.closed {
		return errors.New("write after close")
	}
	out.count++
	return nil
}

func (out *fakeOutput) Close() error {
	out.closed = true
	return nil
}

func TestEmitterClose(t *testing.T) {
	in := &fakeInput{ch: make(chan *protocol.Message, 100)}
	for i := 0; i < 100; i++ {
		in.ch <- &protocol.Message{Method: "/a/b"}
	}
	out := &fakeOutput{}
	emitter := NewEmitter(filter.NewFilterChain(), nil)
	emitter.Close() // 尚未启动
	emitter.Start(&InOutPlugins{Inputs: []PluginReader{in}, Outputs: []PluginWriter{out}})
	emitter.Close()
	emitter.Close()
	// 关闭前已读取的消息不能丢失
	assert.Equal(t, 100, out.count)
	assert.True(t, out.closed)
}
