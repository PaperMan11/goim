package kafka

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl/plain"
	"github.com/zeromicro/go-zero/core/logx"

	"github.com/PaperMan11/goim/pkg/metrics"
	"github.com/PaperMan11/goim/pkg/queue"
	"github.com/PaperMan11/goim/pkg/utils/timex"
)

type KafkaProducer struct {
	topic    string
	producer *kafka.Writer
}

type ProducerOptions struct {
	// kafka.Writer options
	allowAutoTopicCreation bool
	balancer               kafka.Balancer

	// syncPush is used to enable sync push
	syncPush bool
}

type ProducerOption func(*ProducerOptions)

func MustNewProducer(cfg KafkaConfig, opts ...ProducerOption) *KafkaProducer {
	producer, err := NewProducer(cfg, opts...)
	if err != nil {
		logx.Must(err)
	}
	return producer
}

func NewProducer(cfg KafkaConfig, opts ...ProducerOption) (*KafkaProducer, error) {
	writerConfig := kafka.WriterConfig{
		Brokers:  cfg.Brokers,
		Topic:    cfg.Topic,
		Balancer: &kafka.LeastBytes{},
		// 攒批参数全部来自配置：kafka-go 默认 BatchTimeout=1s，低并发下单条消息
		// 要等满 1s 批超时才发出，send_msg 端到端被拖到秒级。
		BatchSize:    cfg.BatchSize,
		BatchTimeout: cfg.BatchTimeout,
		BatchBytes:   cfg.BatchBytes,
	}

	if len(cfg.Username) > 0 && len(cfg.Password) > 0 {
		writerConfig.Dialer = &kafka.Dialer{
			SASLMechanism: plain.Mechanism{
				Username: cfg.Username,
				Password: cfg.Password,
			},
		}
	}

	if len(cfg.CaFile) > 0 {
		caCert, err := os.ReadFile(cfg.CaFile)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrReadCAFile, err)
		}

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("%w: invalid PEM format", ErrAppendCertToPEM)
		}

		if writerConfig.Dialer == nil {
			writerConfig.Dialer = &kafka.Dialer{}
		}
		writerConfig.Dialer.TLS = &tls.Config{
			RootCAs:            caCertPool,
			InsecureSkipVerify: cfg.InsecureTLS,
		}
	}

	producer := kafka.NewWriter(writerConfig)

	var options ProducerOptions
	for _, opt := range opts {
		opt(&options)
	}

	if options.balancer != nil {
		producer.Balancer = options.balancer
	}
	if options.syncPush {
		// syncPush 语义是"发出即落"，攒批会让它失去意义：单条成批后
		// BatchSize=1 会让 writer 收到消息就立即 flush，不受 BatchTimeout 影响。
		producer.BatchSize = 1
	}
	producer.AllowAutoTopicCreation = options.allowAutoTopicCreation

	return &KafkaProducer{
		topic:    cfg.Topic,
		producer: producer,
	}, nil
}

func (p *KafkaProducer) Push(ctx context.Context, value string) error {
	return p.PushWithKey(ctx, strconv.FormatInt(timex.UnixNano(), 10), value)
}

func (p *KafkaProducer) PushWithKey(ctx context.Context, key, value string) error {
	return p.PushWithHeaders(ctx, key, nil, value)
}

// PushWithHeaders 投递携带自定义消息头的消息。所有投递路径最终都汇入这里，
// trace 上下文在此统一注入消息头，保证消费端能接到生产端同一条 trace 上。
func (p *KafkaProducer) PushWithHeaders(ctx context.Context, key string, headers map[string][]byte, value string) error {
	kafkaHeaders := make([]kafka.Header, 0, len(headers)+3)
	for k, v := range headers {
		kafkaHeaders = append(kafkaHeaders, kafka.Header{
			Key:   k,
			Value: v,
		})
	}

	msg := kafka.Message{
		Key:     []byte(key),
		Value:   []byte(value),
		Headers: injectTraceHeaders(ctx, kafkaHeaders),
	}
	return p.pushMessage(ctx, msg)
}

func (p *KafkaProducer) pushMessage(ctx context.Context, msg kafka.Message) error {
	start := timex.Now()
	msgSize := float64(len(msg.Value))

	err := p.producer.WriteMessages(ctx, msg)
	duration := time.Since(start).Seconds()

	metrics.KafkaProducerMessageSizeBytes.ObserveFloat(msgSize, p.topic)
	metrics.KafkaProducerSendDurationSeconds.ObserveFloat(duration, p.topic)

	if err != nil {
		metrics.KafkaProducerMessagesTotal.Inc(p.topic, "failed")
		metrics.KafkaProducerErrorsTotal.Inc(p.topic, "send_error")
		return err
	}

	metrics.KafkaProducerMessagesTotal.Inc(p.topic, "success")
	return nil
}

func (p *KafkaProducer) PushMessage(ctx context.Context, msg queue.Message) error {
	kafkaHeaders := make([]kafka.Header, 0, len(msg.Header()))
	for k, v := range msg.Header() {
		kafkaHeaders = append(kafkaHeaders, kafka.Header{
			Key:   k,
			Value: v,
		})
	}

	kafkaMsg := kafka.Message{
		Key:     msg.Key(),
		Value:   msg.Value(),
		Headers: injectTraceHeaders(ctx, kafkaHeaders),
	}
	return p.pushMessage(ctx, kafkaMsg)
}

func (p *KafkaProducer) Close() error {
	return p.producer.Close()
}

func (p *KafkaProducer) Name() string {
	return p.topic
}

func WithAllowAutoTopicCreation(allowAutoTopicCreation bool) ProducerOption {
	return func(o *ProducerOptions) {
		o.allowAutoTopicCreation = allowAutoTopicCreation
	}
}

func WithBalancer(balancer kafka.Balancer) ProducerOption {
	return func(o *ProducerOptions) {
		o.balancer = balancer
	}
}

// WithHashBalancer 按 message key 哈希选分区：相同 key（如会话 ID）的消息
// 固定落入同一分区，从而保证同会话消息在消费端串行有序。
// 默认的 LeastBytes 均衡器只按字节量分发、忽略 key，无法提供该保证。
func WithHashBalancer() ProducerOption {
	return WithBalancer(&kafka.Hash{})
}

func WithSyncPush(syncPush bool) ProducerOption {
	return func(o *ProducerOptions) {
		o.syncPush = syncPush
	}
}
