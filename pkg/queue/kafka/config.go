package kafka

import "time"

type Offset string

const (
	OffsetFirst Offset = "first"
	OffsetLast  Offset = "last"
)

type KafkaConfig struct {
	Brokers     []string
	Topic       string
	GroupID     string
	Offset      Offset `json:",options=first|last,default=last"`
	MinBytes    int    `json:",default=10240"`
	MaxBytes    int    `json:",default=10485760"`
	Username    string `json:",optional"`
	Password    string `json:",optional"`
	CaFile      string `json:",optional"`
	InsecureTLS bool   `json:",default=false"`
	Consumers   int    `json:",default=1"`
	Processors  int    `json:",default=8"`
	ForceCommit bool   `json:",default=true"`
	OrderCommit bool   `json:",default=false"` // 是否按顺序提交)
	// KeySharding 按消息 key（如 conversationID）hash 分发到固定 consumeLoop，
	// 使同 key 消息严格串行处理。与 OrderCommit 互斥，OrderCommit 优先。
	KeySharding bool `json:",default=false"`

	// 以下为生产者攒批参数，Consumer 不使用（同一结构体供收发两侧共用）。

	// BatchSize 单批最多堆积多少条消息，攒够立即 flush。
	// 高并发下由它提前触发发送，决定吞吐上限。
	BatchSize int `json:",default=100"`
	// BatchTimeout 单批最长等待时间，超时即 flush（即使没攒满）。
	// kafka-go 默认 1s，低并发时单条消息几乎必然等满 1s 才发出；
	// IM 场景应压到毫秒级（默认 5ms）：单条消息额外延迟 ≤ BatchTimeout，
	// 而并发消息仍会在窗口内合并成一次 produce 请求，吞吐不会退化为逐条同步 flush。
	BatchTimeout time.Duration `json:",default=5ms"`
	// BatchBytes 单批最大字节数，超过即 flush。与 BatchSize 共同限制单次请求体积，
	// 避免大消息（图片/引用/长文本）把一批撑得过大。
	BatchBytes int `json:",default=1048576"`
}
