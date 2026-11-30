package internal

import (
	"context"
	"runtime"

	"github.com/PaperMan11/goim/pkg/apiresp/errx"
	"github.com/PaperMan11/goim/pkg/mcontext"
	"github.com/PaperMan11/goim/pkg/msgprocessor"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	pbmsggateway "github.com/PaperMan11/goim/pkg/protocol/msggateway"
	"github.com/PaperMan11/goim/pkg/protocol/sdkws"
	"github.com/PaperMan11/goim/pkg/utils/workerpool"
	"github.com/zeromicro/go-zero/core/logc"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/PaperMan11/goim/pkg/authverify"
)

type HubServer struct {
	pbmsggateway.UnimplementedMsgGatewayServer
	hubServerConf *HubServerConf
	wsServer      WsServer
	authVerifier  authverify.AuthVerifyService
	pushPool      *workerpool.WorkerPool[*pushTask]
}

type pushTask struct {
	ctx     context.Context
	respMsg *Response
	userID  string
	result  chan<- *pushResult
}

type pushResult struct {
	userID string
	result *pbmsggateway.SingleMsgToUserResults
}

func NewHubServer(wsServer WsServer, authVerifier authverify.AuthVerifyService, hubServerConf *HubServerConf) *HubServer {
	h := &HubServer{
		hubServerConf: hubServerConf,
		wsServer:      wsServer,
		authVerifier:  authVerifier,
	}
	h.pushPool = workerpool.New(h.processPushTask, runtime.NumCPU(), 1024)
	return h
}

func (h *HubServer) Start() error {
	logx.Infof("HubServer Started")
	h.pushPool.Start()
	return nil
}

func (h *HubServer) Stop() error {
	h.pushPool.Stop()
	logx.Infof("HubServer Stopped")
	return nil
}

// requireAdmin 校验：上下文中的操作人必须是 IM 管理员。
// 校验失败时自动打 error log 并返回统一错误。
func (h *HubServer) requireAdmin(ctx context.Context) error {
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	isAdmin, err := h.authVerifier.IsIMAdmin(ctx, opUserID)
	if err != nil {
		logc.Errorf(ctx, "failed to check if user is IM admin, opUserID=%s err=%v", opUserID, err)
		return errx.InternalError.WrapWithError(err)
	}
	if !isAdmin {
		return errx.NoPermissionError.Wrap("user is not IM admin")
	}
	return nil
}

// requireSelfOrAdmin 校验：操作人必须是 targetUserID 本人，或是 IM 管理员。
func (h *HubServer) requireSelfOrAdmin(ctx context.Context, targetUserID string) error {
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	ok, err := h.authVerifier.CheckAccess(ctx, targetUserID, opUserID)
	if err != nil {
		logc.Errorf(ctx, "check access failed, opUserID=%s targetUserID=%s err=%v", opUserID, targetUserID, err)
		return errx.InternalError.WrapWithError(err)
	}
	if !ok {
		logc.Errorf(ctx, "access denied, opUserID=%s targetUserID=%s", opUserID, targetUserID)
		return errx.NoPermissionError
	}
	return nil
}

func (h *HubServer) processPushTask(task *pushTask) {
	userConns := h.wsServer.GetUserConnections(task.userID)
	if len(userConns) == 0 {
		task.result <- &pushResult{userID: task.userID, result: nil}
		return
	}
	result := &pbmsggateway.SingleMsgToUserResults{
		UserID: task.userID,
		Resp:   make([]*pbmsggateway.SingleMsgToUserPlatform, 0, len(userConns)),
	}
	for _, conn := range userConns {
		clientInfo := conn.Context().HandshakeInfo()
		sendRes := &pbmsggateway.SingleMsgToUserPlatform{
			ResultCode:     0,
			RecvID:         task.userID,
			RecvPlatFormID: clientInfo.GetPlatformID(),
		}
		if err := conn.SendResponse(task.respMsg); err != nil {
			logc.Errorf(task.ctx, "failed to send message to conn %s: %v", conn.ID(), err)
			sendRes.ResultCode = 1
		}
		result.Resp = append(result.Resp, sendRes)
	}
	task.result <- &pushResult{userID: task.userID, result: result}
}

func (h *HubServer) OnlinePushMsg(context.Context, *pbmsggateway.OnlinePushMsgReq) (*pbmsggateway.OnlinePushMsgResp, error) {
	return nil, status.Errorf(codes.Unimplemented, "method OnlinePushMsg not implemented")
}

func (h *HubServer) GetUsersOnlineStatus(ctx context.Context, req *pbmsggateway.GetUsersOnlineStatusReq) (*pbmsggateway.GetUsersOnlineStatusResp, error) {
	if err := h.requireAdmin(ctx); err != nil {
		return nil, err
	}

	resp := &pbmsggateway.GetUsersOnlineStatusResp{
		SuccessResult: make([]*pbmsggateway.GetUsersOnlineStatusResp_SuccessResult, 0),
		FailedResult:  make([]*pbmsggateway.GetUsersOnlineStatusResp_FailedDetail, 0),
	}
	for _, userID := range req.UserIDs {
		userConns := h.wsServer.GetUserConnections(userID)
		successResult := &pbmsggateway.GetUsersOnlineStatusResp_SuccessResult{
			UserID:               userID,
			Status:               constant.Offline,
			DetailPlatformStatus: make([]*pbmsggateway.GetUsersOnlineStatusResp_SuccessDetail, 0),
		}
		for _, conn := range userConns {
			clientInfo := conn.Context().HandshakeInfo()
			successResult.Status = constant.Online
			successResult.DetailPlatformStatus = append(successResult.DetailPlatformStatus, &pbmsggateway.GetUsersOnlineStatusResp_SuccessDetail{
				PlatformID:   clientInfo.GetPlatformID(),
				ConnID:       conn.ID(),
				IsBackground: clientInfo.GetIsBackground(),
				Token:        clientInfo.GetToken(),
			})
		}
		resp.SuccessResult = append(resp.SuccessResult, successResult)
	}
	return resp, nil
}

func (h *HubServer) OnlineBatchPushOneMsg(context.Context, *pbmsggateway.OnlineBatchPushOneMsgReq) (*pbmsggateway.OnlineBatchPushOneMsgResp, error) {
	return nil, status.Errorf(codes.Unimplemented, "method OnlineBatchPushOneMsg not implemented")
}

func (h *HubServer) SuperGroupOnlineBatchPushOneMsg(ctx context.Context, req *pbmsggateway.OnlineBatchPushOneMsgReq) (*pbmsggateway.OnlineBatchPushOneMsgResp, error) {
	userIDs := req.GetPushToUserIDs()
	resp := &pbmsggateway.OnlineBatchPushOneMsgResp{
		SinglePushResult: make([]*pbmsggateway.SingleMsgToUserResults, 0, len(userIDs)),
	}

	if len(userIDs) == 0 {
		return resp, nil
	}

	var pushMsg sdkws.PushMessages
	// 信封 key 必须与落库/拉取保持同一个会话视角：统一用聊天视角（si_/sg_/sn_），
	// 不能再按 Options 重算成 n_ 通知视角，否则同一条消息落库在 si_、推送却归属 n_。
	conversationID := msgprocessor.GetChatConversationIDByMsg(req.MsgData)
	m := map[string]*sdkws.PullMsgs{conversationID: {Msgs: []*sdkws.MsgData{req.MsgData}}}
	// 分桶按"会话类别"而不是"消息是否落库"：单聊/群聊会话里的普通消息与通知类消息
	// （1204/1205 tips、typing、已读回执、1203 等）都属于该会话，统一放 Msgs；
	// 只有通知会话（sn_/n_）的消息放 NotificationMsgs。
	if msgprocessor.IsNotification(conversationID) {
		pushMsg.NotificationMsgs = m
	} else {
		pushMsg.Msgs = m
	}
	marshaledMsg, err := proto.Marshal(&pushMsg)
	if err != nil {
		logc.Errorf(ctx, "failed to marshal push message: %v", err)
		return nil, errx.DataError.WrapWithError(err)
	}
	respMsg := &Response{
		ReqIdentifier: WSPushMsg,
		OperationID:   mcontext.GetOperationIDFromContext(ctx),
		Data:          marshaledMsg,
	}

	resultCh := make(chan *pushResult, len(userIDs))
	failedCount := 0

	for _, userID := range userIDs {
		task := &pushTask{
			ctx:     ctx,
			respMsg: respMsg,
			userID:  userID,
			result:  resultCh,
		}
		if !h.pushPool.TrySubmit(task) {
			logx.Infof("push task channel is full, userID: %s will be processed synchronously", userID)
			go h.processPushTask(task)
			failedCount++
		}
	}

	for i := 0; i < len(userIDs); i++ {
		result := <-resultCh
		if result.result != nil {
			resp.SinglePushResult = append(resp.SinglePushResult, result.result)
		}
	}

	if failedCount > 0 {
		logx.Infof("SuperGroupOnlineBatchPushOneMsg: %d tasks fell back to synchronous processing due to channel full", failedCount)
	}

	return resp, nil
}

func (h *HubServer) KickUserOffline(ctx context.Context, req *pbmsggateway.KickUserOfflineReq) (*pbmsggateway.KickUserOfflineResp, error) {
	devices := make(map[string]struct{}, len(req.DeviceIDs))
	for _, deviceID := range req.DeviceIDs {
		if deviceID != "" {
			devices[deviceID] = struct{}{}
		}
	}
	totalKicked := 0
	for _, userID := range req.KickUserIDList {
		userConns := h.wsServer.GetUserConnections(userID)
		for _, conn := range userConns {
			if req.PlatformID != 0 && conn.Context().HandshakeInfo().GetPlatformID() != req.PlatformID {
				continue
			}
			// 指定设备时只踢匹配的连接，避免误伤同平台其他设备。
			if len(devices) > 0 {
				if _, ok := devices[conn.Context().HandshakeInfo().GetDeviceID()]; !ok {
					continue
				}
			}
			h.wsServer.Kick(conn)
			totalKicked++
		}
	}
	logc.Infof(ctx, "kick user offline success, userCount: %d, platformID: %d, deviceCount: %d, kickedConns: %d",
		len(req.KickUserIDList), req.PlatformID, len(devices), totalKicked)
	return &pbmsggateway.KickUserOfflineResp{}, nil
}

func (h *HubServer) MultiTerminalLoginCheck(ctx context.Context, req *pbmsggateway.MultiTerminalLoginCheckReq) (*pbmsggateway.MultiTerminalLoginCheckResp, error) {
	clients := h.wsServer.GetUserConnections(req.UserID)
	if len(clients) == 0 {
		return nil, errx.ConnResetError
	}
	for _, conn := range clients {
		if conn.Context().HandshakeInfo().GetPlatformID() == req.PlatformID {
			err := h.wsServer.CheckMultiTerminalLogin(conn.ID())
			if err != nil {
				logc.Errorf(ctx, "failed to check multi terminal login: userID %s, platformID %d, err: %v", req.UserID, req.PlatformID, err)
				return nil, errx.InternalError
			}
			break
		}
	}

	return &pbmsggateway.MultiTerminalLoginCheckResp{}, nil
}
