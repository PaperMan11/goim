package internal

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"

	"go.opentelemetry.io/otel"

	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// wsTracerName 作为 tracer（instrumentation scope）名称，在 Jaeger 中与
// go-zero 的 HTTP/gRPC 埋点区分开。
const wsTracerName = "github.com/PaperMan11/goim/im-msggateway"

var wsTracer = otel.Tracer(wsTracerName)

// startHandshakeSpan 创建握手 span（连接链路的唯一根）。
//
// 父上下文用 context.WithoutCancel(r.Context())：ServeHTTP 返回会 cancel 请求 ctx，
// 而 WebSocket 连接寿命远长于握手请求；这里既保留请求 ctx 的值，又切断取消信号，
// 避免连接上的后续事件/RPC 因握手请求结束而被取消。
//
// 该 span 只覆盖握手段（ServeHTTP 返回即 End），不为整条连接保留长寿 span。
func startHandshakeSpan(r *http.Request) (context.Context, trace.Span) {
	return wsTracer.Start(context.WithoutCancel(r.Context()), "ws.handshake",
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String("http.request.method", r.Method),
			attribute.String("url.path", r.URL.Path),
			attribute.String("client.address", r.RemoteAddr),
			attribute.String("server.address", r.Host),
		))
}

// handshakeAttrs 握手参数解析后的业务属性。userID/platformID 此刻仍来自客户端自报，
// 鉴权通过后才可信（由 Verify 校验一致），仅用于排障定位。
func handshakeAttrs(info HandshakeInfo) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("ws.user_id", info.GetUserID()),
		attribute.Int("ws.platform_id", int(info.GetPlatformID())),
		attribute.String("ws.device_id", info.GetDeviceID()),
		attribute.String("ws.operation_id", info.GetOperationID()),
		attribute.String("ws.sdk_type", info.GetSDKType()),
		attribute.String("ws.sdk_version", info.GetSDKVersion()),
		attribute.Bool("ws.background", info.GetIsBackground()),
	}
}

// startConnEventSpan 连接级事件 span（上线注册、断连等一次性事件）。
//
// 连接上不持有长寿 span：每个事件都从连接 context（内含握手 span 的 span context）
// 新开一条短 span，父子关系由 context 传递，span 不会长期未结束。
func startConnEventSpan(conn Connection, name string) (context.Context, trace.Span) {
	info := conn.Context().HandshakeInfo()
	return wsTracer.Start(conn.Context(), name,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("ws.conn_id", conn.ID()),
			attribute.String("ws.user_id", info.GetUserID()),
			attribute.Int("ws.platform_id", int(info.GetPlatformID())),
			attribute.String("ws.device_id", info.GetDeviceID()),
		))
}

// isTimeoutErr 判断是否为读/写超时（心跳超时的底层表现）。
func isTimeoutErr(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// closeReason 断连原因归类，写入 ws.close.reason 便于按原因筛选断连 span。
// abnormal 表示是否属于异常断开（异常时打错误状态并记录 error）。
func closeReason(err error) (reason string, abnormal bool) {
	if err == nil {
		return "closed", false
	}
	if isTimeoutErr(err) {
		return "heartbeat_timeout", true
	}

	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		switch closeErr.Code {
		case websocket.CloseNormalClosure, websocket.CloseGoingAway:
			return "peer_closed", false
		case websocket.CloseNoStatusReceived:
			// 客户端直接断开 TCP（未发 close 帧），如进程被杀；不算服务端异常
			return "peer_gone", false
		}
	}
	return "conn_error", true
}

// recordHeartbeatTimeout 心跳超时事件 span：pongWait 内未收到任何数据/心跳，
// 读超时后连接会被移除。单独打一条 span，与主动断开/踢下线区分开。
func recordHeartbeatTimeout(conn Connection, err error) {
	_, span := startConnEventSpan(conn, "ws.heartbeat.timeout")
	span.RecordError(err)
	span.SetStatus(codes.Error, "heartbeat timeout")
	span.End()
}

// startMessageSpan 消息级 span，受独立开关 WsServerConf.MsgTraceSample 控制：
// 默认 0（关闭），此时不创建 span，只保留既有的 metrics 与日志。
//
// 开启后按比例采样；返回的 span 为 nil 表示未采样，调用方必须判空后再 End。
// 消息 span 的父节点是连接握手 span，因此未采样连接的子 span 会被 SDK 直接丢弃，
// 实际导出量 ≈ 连接采样率 × 消息采样率。
func (h *BusinessHandler) startMessageSpan(ctx context.Context, req *Request) (context.Context, trace.Span) {
	rate := h.msgTraceSample
	if rate <= 0 {
		return ctx, nil
	}
	if rate < 1 && rand.Float64() >= rate {
		return ctx, nil
	}

	return wsTracer.Start(ctx, "ws.message",
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.Int("ws.req_identifier", req.ReqIdentifier),
			attribute.String("ws.msg_incr", req.MsgIncr),
			attribute.String("ws.operation_id", req.OperationID),
			attribute.Int("ws.payload_bytes", len(req.Data)),
		))
}
