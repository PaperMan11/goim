package queue

import (
	"context"
)

type Message interface {
	Key() []byte
	Value() []byte
	Header() map[string][]byte
	Commit(ctx context.Context) error // 手动提交消息
}

type Producer interface {
	Push(ctx context.Context, value string) error
	PushWithKey(ctx context.Context, key, value string) error
	// PushWithHeaders 投递带自定义 header 的消息（header 为 nil 时等价于 PushWithKey），
	// 用于需要随消息透传元数据的场景（如 trace 上下文）。
	PushWithHeaders(ctx context.Context, key string, headers map[string][]byte, value string) error
	Close() error
	Name() string
}

type ConsumeHandler func(ctx context.Context, msg Message) error

type Consumer interface {
	Subscribe(handler ConsumeHandler) error
	Start() error
	Stop() error
	Name() string
}

type MessageQueue interface {
	Producer
	Consumer
}
