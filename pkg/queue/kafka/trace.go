package kafka

import (
	"context"
	"strings"

	"github.com/segmentio/kafka-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/PaperMan11/goim/pkg/queue"
)

// kafkaTracerName 作为 tracer（instrumentation scope）名称，便于在 Jaeger 中
// 与 go-zero 自带的 HTTP/gRPC 埋点区分开。
const kafkaTracerName = "github.com/PaperMan11/goim/pkg/queue/kafka"

var kafkaTracer = otel.Tracer(kafkaTracerName)

// injectTraceHeaders 把 ctx 中的 trace 上下文写成消息头（W3C traceparent/tracestate
// 以及 baggage），消费端据此把消费 span 接到生产端同一条 trace 上。
//
// 使用全局 propagator 做一次 MapCarrier 往返，而不是手写 traceparent 拼接：
// 版本、采样位与 tracestate 的透传规则与 HTTP/gRPC 埋点保持一致。
// ctx 中没有有效 span（如 context.Background()）时 propagator 不会写入任何键，
// 此时原样返回，消息行为与改造前完全一致。
func injectTraceHeaders(ctx context.Context, headers []kafka.Header) []kafka.Header {
	injected := make(propagation.MapCarrier, 3)
	otel.GetTextMapPropagator().Inject(ctx, injected)
	if len(injected) == 0 {
		return headers
	}

	// 保留调用方自定义头，同名 trace 头以当前 ctx 为准（避免重复 key）
	out := make([]kafka.Header, 0, len(headers)+len(injected))
	for _, h := range headers {
		if _, ok := injected[h.Key]; ok {
			continue
		}
		out = append(out, h)
	}
	for k, v := range injected {
		out = append(out, kafka.Header{Key: k, Value: []byte(v)})
	}
	return out
}

// extractTraceContext 从消息头恢复上游 trace 上下文。
// W3C 头按小写读写，这里对键统一小写，兼容其它语言/框架写入的大小写变体。
func extractTraceContext(ctx context.Context, headers map[string][]byte) context.Context {
	if len(headers) == 0 {
		return ctx
	}

	carrier := make(propagation.MapCarrier, len(headers))
	for k, v := range headers {
		carrier[strings.ToLower(k)] = string(v)
	}
	return otel.GetTextMapPropagator().Extract(ctx, carrier)
}

// startConsumeSpan 为单条消息创建消费 span。
// 父上下文取自消息头：有 traceparent 时与该消息的生产链路同属一条 trace；
// 没有时（老消息、未埋点的生产者）退化为本服务内的新根，不会影响消费本身。
// 调用方必须 defer span.End()，否则 span 不会上报。
func (c *KafkaConsumer) startConsumeSpan(ctx context.Context, msg queue.Message, msgSize float64) (context.Context, trace.Span) {
	attrs := []attribute.KeyValue{
		attribute.String("messaging.system", "kafka"),
		attribute.String("messaging.destination.name", c.cfg.Topic),
		attribute.String("messaging.consumer.group.name", c.cfg.GroupID),
		attribute.String("messaging.operation.type", "process"),
		attribute.Float64("messaging.message.body.size", msgSize),
	}
	if wm, ok := msg.(*WrappedMessage); ok {
		attrs = append(attrs,
			attribute.Int("messaging.kafka.partition", wm.Partition),
			attribute.Int64("messaging.kafka.offset", wm.Offset),
		)
	}

	return kafkaTracer.Start(extractTraceContext(ctx, msg.Header()), "kafka.consume "+c.cfg.Topic,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(attrs...))
}
