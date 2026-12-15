package immsgtransfer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/PaperMan11/goim/pkg/protocol/constant"
	pbmsg "github.com/PaperMan11/goim/pkg/protocol/msg"
	"github.com/PaperMan11/goim/pkg/protocol/sdkws"
	"github.com/PaperMan11/goim/pkg/rpcclient/msgservice"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// hasReadSeqRecorder 记录已读进度落库调用；其余方法沿用接口零值嵌入。
type hasReadSeqRecorder struct {
	msgservice.MsgService
	got []*pbmsg.SetConversationHasReadSeqReq
}

func (r *hasReadSeqRecorder) SetConversationHasReadSeq(_ context.Context, in *pbmsg.SetConversationHasReadSeqReq, _ ...grpc.CallOption) (*pbmsg.SetConversationHasReadSeqResp, error) {
	r.got = append(r.got, in)
	return &pbmsg.SetConversationHasReadSeqResp{}, nil
}

// jsonNotificationContent 复刻生产端（msgdispatcher.buildNotificationContent）的编码：
// NotificationElem 走 JSON，detail 内再套一层 tips 的 JSON。
func jsonNotificationContent(t *testing.T, tips *sdkws.MarkAsReadTips) string {
	t.Helper()
	detail, err := json.Marshal(tips)
	if err != nil {
		t.Fatalf("marshal tips: %v", err)
	}
	content, err := json.Marshal(&sdkws.NotificationElem{Detail: string(detail)})
	if err != nil {
		t.Fatalf("marshal notification elem: %v", err)
	}
	return string(content)
}

// protoNotificationContent 构造 proto 二进制编码的通知，验证存量/老格式兼容。
func protoNotificationContent(t *testing.T, tips *sdkws.MarkAsReadTips) string {
	t.Helper()
	detail, err := proto.Marshal(tips)
	if err != nil {
		t.Fatalf("marshal tips: %v", err)
	}
	content, err := proto.Marshal(&sdkws.NotificationElem{Detail: string(detail)})
	if err != nil {
		t.Fatalf("marshal notification elem: %v", err)
	}
	return string(content)
}

func TestHandleReadReceiptDecodesProductionFormat(t *testing.T) {
	tips := &sdkws.MarkAsReadTips{
		MarkAsReadUserID: "user1",
		ConversationID:   "si_user1_user2",
		Seqs:             []int64{3, 7},
		HasReadSeq:       5,
	}

	cases := []struct {
		name    string
		content string
	}{
		{name: "json（生产端当前格式）", content: jsonNotificationContent(t, tips)},
		{name: "proto（兼容兜底）", content: protoNotificationContent(t, tips)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := &hasReadSeqRecorder{}
			mt := &MsgTransfer{msgService: rec}
			mt.handleReadReceipt(context.Background(), []*sdkws.MsgData{{
				ContentType: constant.HasReadReceipt,
				Content:     c.content,
			}})

			if len(rec.got) != 1 {
				t.Fatalf("expect 1 SetConversationHasReadSeq call, got %d", len(rec.got))
			}
			got := rec.got[0]
			if got.ConversationID != tips.ConversationID {
				t.Errorf("conversationID = %q, want %q", got.ConversationID, tips.ConversationID)
			}
			if got.UserID != tips.MarkAsReadUserID {
				t.Errorf("userID = %q, want %q", got.UserID, tips.MarkAsReadUserID)
			}
			// 已读进度取 HasReadSeq 与 Seqs 的最大值，避免批量标记时丢进度
			if got.HasReadSeq != 7 {
				t.Errorf("hasReadSeq = %d, want 7", got.HasReadSeq)
			}
		})
	}
}

func TestHandleReadReceiptSkipsInvalidContent(t *testing.T) {
	rec := &hasReadSeqRecorder{}
	mt := &MsgTransfer{msgService: rec}

	mt.handleReadReceipt(context.Background(), []*sdkws.MsgData{
		{ContentType: constant.HasReadReceipt, Content: "not-a-valid-payload"},
		{ContentType: constant.HasReadReceipt, Content: ""},
	})

	if len(rec.got) != 0 {
		t.Fatalf("invalid content should not trigger db update, got %d calls", len(rec.got))
	}
}
