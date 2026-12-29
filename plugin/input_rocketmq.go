package plugin

import (
	"context"
	"encoding/json"
	"github.com/apache/rocketmq-client-go/v2"
	"github.com/apache/rocketmq-client-go/v2/consumer"
	"github.com/apache/rocketmq-client-go/v2/primitive"
	"github.com/vearne/grpcreplay/protocol"
	"io"
	"sync"
)

type RocketMQInput struct {
	pushConsumer rocketmq.PushConsumer
	topic        string
	msgChan      chan *primitive.MessageExt
	done         chan struct{}
	closeOnce    sync.Once
}

func NewRocketMQInput(nameServers []string, topic, groupName string, accessKey, secretKey string) (*RocketMQInput, error) {
	var in RocketMQInput
	var err error

	in.topic = topic
	in.msgChan = make(chan *primitive.MessageExt, 1)
	in.done = make(chan struct{})
	if len(accessKey) > 0 {
		in.pushConsumer, err = rocketmq.NewPushConsumer(
			consumer.WithConsumeFromWhere(consumer.ConsumeFromFirstOffset),
			consumer.WithGroupName(groupName),
			consumer.WithNsResolver(primitive.NewPassthroughResolver(nameServers)),
			consumer.WithCredentials(primitive.Credentials{
				AccessKey: accessKey,
				SecretKey: secretKey,
			}),
		)
	} else {
		in.pushConsumer, err = rocketmq.NewPushConsumer(
			consumer.WithConsumeFromWhere(consumer.ConsumeFromFirstOffset),
			consumer.WithGroupName(groupName),
			consumer.WithNsResolver(primitive.NewPassthroughResolver(nameServers)),
		)
	}
	if err != nil {
		return nil, err
	}

	selector := consumer.MessageSelector{Type: consumer.TAG, Expression: "*"}
	err = in.pushConsumer.Subscribe(topic, selector, func(ctx context.Context,
		msgs ...*primitive.MessageExt) (consumer.ConsumeResult, error) {
		for i := range msgs {
			select {
			case in.msgChan <- msgs[i]:
			case <-in.done:
				// 正在退出，未处理的消息留给下一次消费
				return consumer.ConsumeRetryLater, nil
			}
		}
		return consumer.ConsumeSuccess, nil
	})
	if err != nil {
		return nil, err
	}

	err = in.pushConsumer.Start()
	return &in, err
}

func (in *RocketMQInput) Read() (*protocol.Message, error) {
	var msgExt *primitive.MessageExt
	select {
	case msgExt = <-in.msgChan:
	case <-in.done:
		// 已经确认消费的消息仍然需要处理
		select {
		case msgExt = <-in.msgChan:
		default:
			return nil, io.EOF
		}
	}
	var pm protocol.Message
	err := json.Unmarshal(msgExt.Body, &pm)
	if err != nil {
		return nil, err
	}
	return &pm, nil
}

func (in *RocketMQInput) Close() (err error) {
	in.closeOnce.Do(func() {
		// 消费回调可能正在写 msgChan，因此不能关闭 msgChan
		close(in.done)
		err = in.pushConsumer.Shutdown()
	})
	return err
}
