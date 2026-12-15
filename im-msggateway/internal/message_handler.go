package internal

import (
	"context"
	"fmt"
	"time"

	"github.com/PaperMan11/goim/im-msggateway/internal/compressor"
	"github.com/PaperMan11/goim/im-msggateway/internal/encoder"
	"github.com/PaperMan11/goim/pkg/apiresp/errx"
	"github.com/PaperMan11/goim/pkg/metrics"
	pbmsg "github.com/PaperMan11/goim/pkg/protocol/msg"
	"github.com/PaperMan11/goim/pkg/protocol/sdkws"
	"github.com/PaperMan11/goim/pkg/rpcclient/msgservice"
	"github.com/PaperMan11/goim/pkg/rpcclient/pushservice"
	"github.com/PaperMan11/goim/pkg/utils/timex"
	"github.com/zeromicro/go-zero/core/logc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
)

type MessageHandler interface {
	Handle(conn Connection, req *Request) error
}

type MessageHandlerFunc func(conn Connection, req *Request) error

func (f MessageHandlerFunc) Handle(conn Connection, req *Request) error {
	return f(conn, req)
}

type MessagePipeline struct {
	handlers []Middleware
	handler  MessageHandler
}

type Middleware func(next MessageHandler) MessageHandler

func NewMessagePipeline(handler MessageHandler, middlewares ...Middleware) *MessagePipeline {
	pipeline := &MessagePipeline{
		handler: handler,
	}
	pipeline.handlers = append(pipeline.handlers, middlewares...)
	return pipeline
}

func (p *MessagePipeline) Handle(conn Connection, req *Request) error {
	handler := p.handler
	for i := len(p.handlers) - 1; i >= 0; i-- {
		handler = p.handlers[i](handler)
	}
	return handler.Handle(conn, req)
}

func (p *MessagePipeline) HandleRaw(conn Connection, message []byte) error {
	start := timex.Now()
	defer func() {
		duration := float64(time.Since(start).Milliseconds())
		metrics.MsgHandleDurationHistogram.ObserveFloat(duration)
	}()

	req := MallocRequest()
	defer FreeRequest(req)

	compression := conn.Context().HandshakeInfo().GetCompression()
	compressor := compressor.GetCompressor(compression)
	decompressed, err := compressor.Decompress(message)
	if err != nil {
		metrics.MsgHandleErrorCounter.Inc("decompress_failed")
		logc.Errorf(conn.Context(), "decompress message error: %v", err)
		return err
	}

	sdkType := conn.Context().HandshakeInfo().GetSDKType()
	decoder := encoder.GetEncoder(sdkType)
	if err := decoder.Unmarshal(decompressed, req); err != nil {
		metrics.MsgHandleErrorCounter.Inc("unmarshal_failed")
		logc.Errorf(conn.Context(), "unmarshal message error: %v", err)
		return err
	}

	return p.Handle(conn, req)
}

// ----------------------------------------------------
// BusinessHandler 处理业务消息
// ----------------------------------------------------

type BusinessHandler struct {
	pushService pushservice.PushService
	msgService  msgservice.MsgService
	// msgTraceSample 消息级 span 采样比例（0~1），0 表示关闭（默认）。
	// 独立于连接级埋点：消息量大、排障价值低于连接事件，只按需开启。
	msgTraceSample float64
}

type BusinessHandlerOption func(*BusinessHandler)

// WithMsgTraceSample 设置消息级 span 采样比例，默认 0（关闭）。
// 开启方式：配置项 WsServer.MsgTraceSample（环境变量 WS_MSG_TRACE_SAMPLE）。
func WithMsgTraceSample(rate float64) BusinessHandlerOption {
	return func(h *BusinessHandler) {
		if rate < 0 {
			rate = 0
		}
		if rate > 1 {
			rate = 1
		}
		h.msgTraceSample = rate
	}
}

func NewBusinessHandler(pushService pushservice.PushService, msgService msgservice.MsgService, opts ...BusinessHandlerOption) *BusinessHandler {
	h := &BusinessHandler{
		pushService: pushService,
		msgService:  msgService,
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

func (h *BusinessHandler) Handle(conn Connection, req *Request) error {
	// 派生本条消息的处理 context：仅 operationID 覆盖为消息携带值，
	// 其余（opUserID/token/platform/connID/clientIP/取消信号）沿用连接级。
	ctx := WithMessageOperationID(conn.Context(), req.OperationID)
	logc.Debugf(ctx, "handle business message: %+v", req)
	if conn.Server().Config().EnableAuth && conn.Context().HandshakeInfo().GetUserID() != req.SenderID {
		h.reply(ctx, conn, req, errx.DataError.Wrap("senderID not match"), nil)
		return fmt.Errorf("senderID not match: %s, expect %s", req.SenderID, conn.Context().HandshakeInfo().GetUserID())
	}

	var (
		err    error
		data   []byte
		opName string
	)

	start := timex.Now()
	defer func() {
		duration := float64(time.Since(start).Milliseconds())
		metrics.BusinessOpDurationHistogram.ObserveFloat(duration, opName)
		if err != nil {
			metrics.BusinessOpErrorCounter.Inc(opName)
		}
	}()

	// 消息级 span：默认关闭（msgTraceSample=0），开启后按比例采样。
	// 未采样时 span 为 nil，不产生任何开销；采样到则在函数出口统一 End，
	// 每条消息一条短 span，不会出现未结束的 span 累积。
	ctx, msgSpan := h.startMessageSpan(ctx, req)
	if msgSpan != nil {
		defer func() {
			if opName != "" {
				msgSpan.SetAttributes(attribute.String("ws.op_name", opName))
			}
			if err != nil {
				msgSpan.RecordError(err)
				msgSpan.SetStatus(codes.Error, err.Error())
			}
			msgSpan.End()
		}()
	}

	switch req.ReqIdentifier {
	case WSGetNewestSeq:
		opName = "get_newest_seq"
		metrics.BusinessOpCounter.Inc(opName)
		data, err = h.handleGetNewestSeq(ctx, req)
	case WSPullMsgBySeqList:
		opName = "pull_msg_by_seq"
		metrics.BusinessOpCounter.Inc(opName)
		metrics.PullMsgCounter.Inc("by_seq_list")
		data, err = h.handlePullMsgBySeqList(ctx, req)
	case WSSendMsg:
		opName = "send_msg"
		metrics.BusinessOpCounter.Inc(opName)
		metrics.SendMsgCounter.Inc("normal")
		data, err = h.handleSendMsg(ctx, req)
	case WSSendSignalMsg:
		opName = "send_signal_msg"
		metrics.BusinessOpCounter.Inc(opName)
		metrics.SendMsgCounter.Inc("signal")
		data, err = h.handleSendSignalMsg(ctx, req)
	case WSPullMsg:
		opName = "pull_msg"
		metrics.BusinessOpCounter.Inc(opName)
		metrics.PullMsgCounter.Inc("normal")
		data, err = h.handlePullMsg(ctx, req)
	case WSGetConvMaxReadSeq:
		opName = "get_conv_max_read_seq"
		metrics.BusinessOpCounter.Inc(opName)
		data, err = h.handleGetConvMaxReadSeq(ctx, req)
	case WsPullConvLastMessage:
		opName = "pull_conv_last_msg"
		metrics.BusinessOpCounter.Inc(opName)
		metrics.PullMsgCounter.Inc("last_message")
		data, err = h.handlePullConvLastMessage(ctx, req)
	case WSPushMsg:
		opName = "push_msg"
		metrics.BusinessOpCounter.Inc(opName)
		data, err = h.handlePushMsg(ctx, req)
	case WSKickOnlineMsg:
		opName = "kick_online"
		metrics.BusinessOpCounter.Inc(opName)
		data, err = h.handleKickOnlineMsg(ctx, req)
	case WSLogoutMsg:
		opName = "logout"
		metrics.BusinessOpCounter.Inc(opName)
		data, err = h.handleLogoutMsg(ctx, req)
	case WSSetBackgroundStatus:
		opName = "set_background_status"
		metrics.BusinessOpCounter.Inc(opName)
		data, err = h.handleSetBackgroundStatus(ctx, req)
	case WSSubUserOnlineStatus:
		opName = "sub_online_status"
		metrics.BusinessOpCounter.Inc(opName)
		metrics.SubscribeCounter.Inc("online_status")
		data, err = h.handleSubUserOnlineStatus(ctx, req)
	case WSDataError:
		opName = "data_error"
		metrics.BusinessOpCounter.Inc(opName)
		data, err = h.handleDataError(ctx, req)
	default:
		opName = "unknown_message"
		err = errx.UnknownMessageError.Wrap(fmt.Sprintf("reqIdentifier: %d", req.ReqIdentifier))
		logc.Errorf(ctx, "unknown message: %+v", req)
	}
	return h.reply(ctx, conn, req, err, data)
}

func (h *BusinessHandler) reply(ctx context.Context, conn Connection, req *Request, err error, data []byte) error {
	errInfo := errx.Success
	if err != nil {
		errInfo = errx.ParseError(err)
	}
	reply := Response{
		ReqIdentifier: req.ReqIdentifier,
		MsgIncr:       req.MsgIncr,
		OperationID:   req.OperationID,
		ErrCode:       errInfo.Code,
		ErrMsg:        errInfo.Error(),
		Data:          data,
	}

	// 协议不做改动（ack 结构保持不变）；排障时用 trace_id/span_id 在日志里
	// 反查单条消息：trace_id 对应整条连接链路，span_id 仅在消息级 span 开启时才有意义。
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		logc.Debugf(ctx, "ws reply, reqIdentifier: %d, msgIncr: %s, errCode: %d, traceID: %s, spanID: %s",
			req.ReqIdentifier, req.MsgIncr, errInfo.Code, sc.TraceID(), sc.SpanID())
	}

	if err := conn.SendResponse(&reply); err != nil {
		return err
	}

	if req.ReqIdentifier == WSLogoutMsg {
		return errx.LogoutError.Wrap(fmt.Sprintf("userID: %s", conn.Context().HandshakeInfo().GetUserID()))
	}
	return nil
}

// handleGetNewestSeq 处理获取最新消息序列请求
func (h *BusinessHandler) handleGetNewestSeq(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData sdkws.GetMaxSeqReq
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "get_newest_seq req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("get_newest_seq req data unmarshal error")
	}
	resp, err := h.msgService.GetMaxSeq(ctx, &reqData)
	if err != nil {
		return nil, err
	}
	respData, err = proto.Marshal(resp)
	if err != nil {
		return nil, errx.DataError.Wrap("get_newest_seq resp data marshal error")
	}
	return respData, nil
}

// handleSendMsg 处理发送消息请求
func (h *BusinessHandler) handleSendMsg(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData sdkws.MsgData
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "send_msg req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("send_msg req data unmarshal error")
	}
	resp, err := h.msgService.SendMsg(ctx, &pbmsg.SendMsgReq{
		MsgData: &reqData,
	})
	if err != nil {
		// RPC 失败原样透传给发送方（如落库失败 90002），SDK 收到 errCode 非 0 可重发
		return nil, err
	}
	// 1003 ack 按契约返回 UserSendMsgResp：同步提交路径下携带 seq/conversationID，
	// 客户端据此做去重与缺口判断（G4）
	respData, err = proto.Marshal(sendMsgRespToUser(resp))
	if err != nil {
		return nil, errx.DataError.Wrap("send_msg resp data marshal error")
	}
	return respData, nil
}

// sendMsgRespToUser 把 SendMsgResp 映射为 SDK 侧 1003 ack 契约 UserSendMsgResp。
// 不能直接透传 SendMsgResp：其 modify 字段占 wire 字段 4，而 UserSendMsgResp 的
// 字段 4 是 seq，跨类型解析会因 wire type 不匹配而失败。
func sendMsgRespToUser(resp *pbmsg.SendMsgResp) *sdkws.UserSendMsgResp {
	return &sdkws.UserSendMsgResp{
		ServerMsgID:    resp.GetServerMsgID(),
		ClientMsgID:    resp.GetClientMsgID(),
		SendTime:       resp.GetSendTime(),
		Seq:            resp.GetSeq(),
		ConversationID: resp.GetConversationID(),
	}
}

// handleSendSignalMsg 处理发送信号消息请求
func (h *BusinessHandler) handleSendSignalMsg(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData sdkws.MsgData
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "send_signal_msg req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("send_signal_msg req data unmarshal error")
	}
	resp, err := h.msgService.SendMsg(ctx, &pbmsg.SendMsgReq{
		MsgData: &reqData,
	})
	if err != nil {
		return nil, err
	}
	respData, err = proto.Marshal(sendMsgRespToUser(resp))
	if err != nil {
		return nil, errx.DataError.Wrap("send_signal_msg resp data marshal error")
	}
	return respData, nil
}

// handlePullMsgBySeqList 处理拉取消消息列表请求
func (h *BusinessHandler) handlePullMsgBySeqList(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData sdkws.PullMessageBySeqsReq
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "pull_msg_by_seq_list req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("pull_msg_by_seq_list req data unmarshal error")
	}
	resp, err := h.msgService.PullMessageBySeqs(ctx, &reqData)
	if err != nil {
		return nil, err
	}
	respData, err = proto.Marshal(resp)
	if err != nil {
		return nil, errx.DataError.Wrap("pull_msg_by_seq_list resp data marshal error")
	}
	return respData, nil
}

// handlePullMsg 处理拉取消消息请求
func (h *BusinessHandler) handlePullMsg(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData pbmsg.GetSeqMessageReq
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "pull_msg req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("pull_msg req data unmarshal error")
	}
	resp, err := h.msgService.GetSeqMessage(ctx, &reqData)
	if err != nil {
		return nil, err
	}
	respData, err = proto.Marshal(resp)
	if err != nil {
		return nil, errx.DataError.Wrap("pull_msg resp data marshal error")
	}
	return respData, nil
}

// handleGetConvMaxReadSeq 处理获取会话最大已读序列请求
func (h *BusinessHandler) handleGetConvMaxReadSeq(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData pbmsg.GetConversationsHasReadAndMaxSeqReq
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "get_conv_max_read_seq req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("get_conv_max_read_seq req data unmarshal error")
	}
	resp, err := h.msgService.GetConversationsHasReadAndMaxSeq(ctx, &reqData)
	if err != nil {
		return nil, err
	}
	respData, err = proto.Marshal(resp)
	if err != nil {
		return nil, errx.DataError.Wrap("get_conv_max_read_seq resp data marshal error")
	}
	return respData, nil
}

// handlePullConvLastMessage 处理拉取会话最后一条消息请求
func (h *BusinessHandler) handlePullConvLastMessage(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData pbmsg.GetLastMessageReq
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "pull_conv_last_msg req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("pull_conv_last_msg req data unmarshal error")
	}
	resp, err := h.msgService.GetLastMessage(ctx, &reqData)
	if err != nil {
		return nil, err
	}
	respData, err = proto.Marshal(resp)
	if err != nil {
		return nil, errx.DataError.Wrap("pull_conv_last_msg resp data marshal error")
	}
	return respData, nil
}

// handlePushMsg 处理推送消息请求
func (h *BusinessHandler) handlePushMsg(ctx context.Context, req *Request) (respData []byte, err error) {
	return nil, errx.DataError.Wrap("push_msg req not support")
}

// handleKickOnlineMsg 处理踢掉旧连接请求
func (h *BusinessHandler) handleKickOnlineMsg(ctx context.Context, req *Request) (respData []byte, err error) {
	return nil, errx.DataError.Wrap("kick_online_msg req not support")
}

// handleLogoutMsg 处理登出请求
func (h *BusinessHandler) handleLogoutMsg(ctx context.Context, req *Request) (respData []byte, err error) {
	return nil, errx.DataError.Wrap("logout_msg req not support")
}

// handleSetBackgroundStatus 处理设置后台状态请求
func (h *BusinessHandler) handleSetBackgroundStatus(ctx context.Context, req *Request) (respData []byte, err error) {
	return nil, errx.DataError.Wrap("set_background_status req not support")
}

// handleSubUserOnlineStatus 处理订阅用户在线状态请求
func (h *BusinessHandler) handleSubUserOnlineStatus(ctx context.Context, req *Request) (respData []byte, err error) {
	var reqData sdkws.SubUserOnlineStatus
	if err := proto.Unmarshal(req.Data, &reqData); err != nil {
		logc.Errorf(ctx, "sub_user_online_status req data unmarshal error: %v", err)
		return nil, errx.DataError.Wrap("sub_user_online_status req data unmarshal error")
	}
	// todo: 处理订阅用户在线状态请求
	return []byte{}, nil
}

// handleDataError 处理数据错误请求
func (h *BusinessHandler) handleDataError(ctx context.Context, req *Request) (respData []byte, err error) {
	return nil, errx.DataError.Wrap("data_error req not support")
}
