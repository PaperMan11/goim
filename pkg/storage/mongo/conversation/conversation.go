package conversation

import (
	"context"
	"errors"
	"time"

	"github.com/PaperMan11/goim/pkg/protocol/constant"
	"github.com/PaperMan11/goim/pkg/storage/model"
	goredis "github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/stores/mon"
	"github.com/zeromicro/go-zero/core/syncx"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var (
	ErrConversationNotFound = errors.New("conversation not found")
	ErrLatestMsgNotFound    = errors.New("conversation latest msg not found")
)

type ConversationModel interface {
	InsertConversation(ctx context.Context, convs []*model.Conversation) error
	UpsertConversation(ctx context.Context, conv *model.Conversation) error
	FindConversationIDsByOwner(ctx context.Context, ownerUserID string) ([]string, error)
	FindConversationsByConvIDs(ctx context.Context, convIDs []string) ([]*model.Conversation, error)
	FindConversation(ctx context.Context, ownerUserID, conversationID string) (*model.Conversation, error)
	FindConversationsByOwner(ctx context.Context, ownerUserID string) ([]*model.Conversation, error)
	FindPinnedConversationIDs(ctx context.Context, ownerUserID string) ([]string, error)
	FindConversationsByIDs(ctx context.Context, ownerUserID string, convIDs []string) ([]*model.Conversation, error)
	// FindConversationOwners 返回 ownerIDs 中已存在该会话的 owner 列表，用于会话创建的幂等判断
	FindConversationOwners(ctx context.Context, ownerIDs []string, conversationID string) ([]string, error)
	UpdateConversation(ctx context.Context, owner, convID string, updates map[string]any) error
	UpdateConversations(ctx context.Context, ownerUserID string, convIDs []string, updates map[string]any) error
	DeleteConversation(ctx context.Context, owner, convID string) error
	DeleteConversationsByOwner(ctx context.Context, ownerUserID string) error
	// 获取不进行推送的会话用户列表
	FindNoRecvConversationUserIDs(ctx context.Context, conversationID string) ([]string, error)
	FindUserNotNotifyConversationIDs(ctx context.Context, ownerUserID string) ([]string, error)
	// FindConversationsNeedClearMsg 查询已开启消息销毁且 msg_destruct_time 已到期（<= timestamp）的会话
	FindConversationsNeedClearMsg(ctx context.Context, timestampMs int64, limit int) ([]*model.Conversation, error)

	UpsertConversationLatestMsg(ctx context.Context, latest *model.ConversationLatestMsg) error
	FindLatestMsg(ctx context.Context, owner, convID string) (*model.ConversationLatestMsg, error)
	FindLatestMsgsByOwner(ctx context.Context, owner string, limit int) ([]*model.ConversationLatestMsg, error)
	DeleteLatestMsg(ctx context.Context, owner, convID string) error
}

type defaultConversationModel struct {
	convMod   *mon.Model
	latestMod *mon.Model
}

func NewConversationModel(convMod, latestMod *mon.Model, barrier syncx.SingleFlight, rdb goredis.UniversalClient, enableCache bool) ConversationModel {
	m := &defaultConversationModel{
		convMod:   convMod,
		latestMod: latestMod,
	}
	// 幂等索引：(owner_user_id, conversation_id) 唯一，防止并发/重试产生重复会话记录
	_ = m.ensureConversationIndexes(context.Background())
	if !enableCache || rdb == nil {
		return m
	}
	return NewCachedConversationModel(m, rdb, barrier)
}

// ensureConversationIndexes 幂等创建会话集合的关键索引。
//
// 1. 唯一索引 (owner_user_id, conversation_id) — 核心防线：
//    创建单聊/群聊会话时是"先查再插"（FindConversationOwners → InsertMany），
//    并发下两个请求都在"查完空、插入前"看到空集合，然后双双 InsertMany 成功 → 重复。
//    唯一索引让第二次插入被拒绝，BulkWrite with upsert 再把它收敛成 update，
//    既幂等又不会抛错。
// 2. 普通索引 owner_user_id — FindConversationsByOwner 等高频查询用。
func (m *defaultConversationModel) ensureConversationIndexes(ctx context.Context) error {
	uniq := mongo.IndexModel{
		Keys: bson.D{
			{Key: "owner_user_id", Value: 1},
			{Key: "conversation_id", Value: 1},
		},
		Options: options.Index().SetUnique(true).SetName("uniq_owner_conv"),
	}
	// CreateOne 对已有索引是 no-op；如果集合里已存在重复 (owner_user_id, conversation_id)
	// 组合，Mongo 会报 DuplicateKeyError 拒绝创建——此时需要先清理重复数据再重启。
	if _, err := m.convMod.Collection.Indexes().CreateOne(ctx, uniq); err != nil {
		return err
	}
	ownerIdx := mongo.IndexModel{
		Keys:    bson.D{{Key: "owner_user_id", Value: 1}},
		Options: options.Index().SetName("idx_owner_user_id"),
	}
	if _, err := m.convMod.Collection.Indexes().CreateOne(ctx, ownerIdx); err != nil {
		return err
	}
	return nil
}

// InsertConversation 批量新建会话，用 BulkWrite + upsert 实现幂等插入。
// 并发/重试导致的重复写（owner_user_id, conversation_id）不会再产生重复文档。
func (m *defaultConversationModel) InsertConversation(ctx context.Context, convs []*model.Conversation) error {
	if len(convs) == 0 {
		return nil
	}
	models := make([]mongo.WriteModel, 0, len(convs))
	for _, conv := range convs {
		if conv == nil || conv.OwnerUserID == "" || conv.ConversationID == "" {
			continue
		}
		filter := bson.M{
			"owner_user_id":   conv.OwnerUserID,
			"conversation_id": conv.ConversationID,
		}
		models = append(models, mongo.NewUpdateOneModel().
			SetFilter(filter).
			SetUpdate(bson.M{"$set": conv}).
			SetUpsert(true))
	}
	if len(models) == 0 {
		return nil
	}
	_, err := m.convMod.Collection.BulkWrite(ctx, models)
	return err
}

func (m *defaultConversationModel) UpsertConversation(ctx context.Context, conv *model.Conversation) error {
	filter := bson.M{
		"owner_user_id":   conv.OwnerUserID,
		"conversation_id": conv.ConversationID,
	}
	opts := options.UpdateOne().SetUpsert(true)
	_, err := m.convMod.Collection.UpdateOne(ctx, filter, bson.M{"$set": conv}, opts)
	return err
}

func (m *defaultConversationModel) FindConversationIDsByOwner(ctx context.Context, ownerUserID string) ([]string, error) {
	type tempItem struct {
		ConversationID string `bson:"conversation_id"`
	}
	var (
		ids   []string
		items []tempItem
	)

	findOpts := options.Find().SetProjection(bson.M{"conversation_id": 1}).SetSort(bson.M{"_id": 1})
	err := m.convMod.Find(ctx, &items, bson.M{"owner_user_id": ownerUserID}, findOpts)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		ids = append(ids, item.ConversationID)
	}
	return ids, nil
}

func (m *defaultConversationModel) FindConversationsByConvIDs(ctx context.Context, convIDs []string) ([]*model.Conversation, error) {
	var convs []*model.Conversation
	filter := bson.M{
		"conversation_id": bson.M{"$in": convIDs},
	}
	cursor, err := m.convMod.Collection.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &convs); err != nil {
		return nil, err
	}
	return convs, nil
}

func (m *defaultConversationModel) FindConversation(ctx context.Context, ownerUserID, conversationID string) (*model.Conversation, error) {
	var conv model.Conversation
	filter := bson.M{
		"owner_user_id":   ownerUserID,
		"conversation_id": conversationID,
	}
	result, err := m.convMod.Collection.FindOne(ctx, filter)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, ErrConversationNotFound
		}
		return nil, err
	}
	if err := result.Decode(&conv); err != nil {
		return nil, err
	}
	return &conv, nil
}

func (m *defaultConversationModel) FindConversationsByOwner(ctx context.Context, ownerUserID string) ([]*model.Conversation, error) {
	var convs []*model.Conversation
	cursor, err := m.convMod.Collection.Find(ctx, bson.M{"owner_user_id": ownerUserID})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &convs); err != nil {
		return nil, err
	}
	return convs, nil
}

func (m *defaultConversationModel) FindPinnedConversationIDs(ctx context.Context, ownerUserID string) ([]string, error) {
	type tempItem struct {
		ConversationID string `bson:"conversation_id"`
	}
	var (
		ids   []string
		items []tempItem
	)
	err := m.convMod.Find(ctx, &items, bson.M{"owner_user_id": ownerUserID, "is_pinned": true},
		options.Find().SetProjection(bson.M{"_id": 0, "conversation_id": 1}))
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		ids = append(ids, item.ConversationID)
	}
	return ids, nil
}

func (m *defaultConversationModel) FindConversationsByIDs(ctx context.Context, ownerUserID string, convIDs []string) ([]*model.Conversation, error) {
	var convs []*model.Conversation
	filter := bson.M{
		"owner_user_id":   ownerUserID,
		"conversation_id": bson.M{"$in": convIDs},
	}
	cursor, err := m.convMod.Collection.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &convs); err != nil {
		return nil, err
	}
	return convs, nil
}

func (m *defaultConversationModel) FindConversationOwners(ctx context.Context, ownerIDs []string, conversationID string) ([]string, error) {
	if len(ownerIDs) == 0 || conversationID == "" {
		return nil, nil
	}
	type tempItem struct {
		OwnerUserID string `bson:"owner_user_id"`
	}
	var items []tempItem
	filter := bson.M{
		"owner_user_id":   bson.M{"$in": ownerIDs},
		"conversation_id": conversationID,
	}
	opts := options.Find().SetProjection(bson.M{"owner_user_id": 1})
	if err := m.convMod.Find(ctx, &items, filter, opts); err != nil {
		return nil, err
	}
	owners := make([]string, 0, len(items))
	for _, item := range items {
		owners = append(owners, item.OwnerUserID)
	}
	return owners, nil
}

func (m *defaultConversationModel) UpdateConversation(ctx context.Context, owner, convID string, updates map[string]any) error {
	filter := bson.M{
		"owner_user_id":   owner,
		"conversation_id": convID,
	}
	_, err := m.convMod.Collection.UpdateOne(ctx, filter, bson.M{"$set": updates})
	return err
}

func (m *defaultConversationModel) UpdateConversations(ctx context.Context, ownerUserID string, convIDs []string, updates map[string]any) error {
	filter := bson.M{
		"owner_user_id":   ownerUserID,
		"conversation_id": bson.M{"$in": convIDs},
	}
	_, err := m.convMod.Collection.UpdateMany(ctx, filter, bson.M{"$set": updates})
	return err
}

func (m *defaultConversationModel) DeleteConversation(ctx context.Context, owner, convID string) error {
	filter := bson.M{
		"owner_user_id":   owner,
		"conversation_id": convID,
	}
	_, err := m.convMod.Collection.DeleteOne(ctx, filter)
	return err
}

func (m *defaultConversationModel) DeleteConversationsByOwner(ctx context.Context, ownerUserID string) error {
	_, err := m.convMod.Collection.DeleteMany(ctx, bson.M{"owner_user_id": ownerUserID})
	return err
}

func (m *defaultConversationModel) FindNoRecvConversationUserIDs(ctx context.Context, conversationID string) ([]string, error) {
	var filterUserIDs []string
	filter := bson.M{
		"conversation_id": conversationID,
		"recv_msg_opt":    bson.M{"$ne": constant.ReceiveMessage},
	}
	findOpts := options.Find().SetProjection(bson.M{"_id": 0, "owner_user_id": 1})
	cursor, err := m.convMod.Collection.Find(ctx, filter, findOpts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &filterUserIDs); err != nil {
		return nil, err
	}
	return filterUserIDs, nil
}

func (m *defaultConversationModel) FindUserNotNotifyConversationIDs(ctx context.Context, ownerUserID string) ([]string, error) {
	var filterUserIDs []string
	filter := bson.M{
		"owner_user_id": ownerUserID,
		"recv_msg_opt":  constant.ReceiveNotNotifyMessage,
	}
	findOpts := options.Find().SetProjection(bson.M{"_id": 0, "conversation_id": 1})
	cursor, err := m.convMod.Collection.Find(ctx, filter, findOpts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &filterUserIDs); err != nil {
		return nil, err
	}
	return filterUserIDs, nil
}

// FindConversationsNeedClearMsg 查询已开启消息销毁且 msg_destruct_time 已到期（<= timestamp）的会话。
// 按 msg_destruct_time 升序取出，保证按到期先后分批清理。
func (m *defaultConversationModel) FindConversationsNeedClearMsg(ctx context.Context, timestampMs int64, limit int) ([]*model.Conversation, error) {
	if timestampMs <= 0 {
		return nil, nil
	}
	filter := bson.M{
		"is_msg_destruct": true,
		"msg_destruct_time": bson.M{
			"$gt":  time.UnixMilli(0),
			"$lte": time.UnixMilli(timestampMs),
		},
	}
	findOpts := options.Find().SetSort(bson.M{"msg_destruct_time": 1})
	if limit > 0 {
		findOpts.SetLimit(int64(limit))
	}

	var convs []*model.Conversation
	cursor, err := m.convMod.Collection.Find(ctx, filter, findOpts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &convs); err != nil {
		return nil, err
	}
	return convs, nil
}

func (m *defaultConversationModel) UpsertConversationLatestMsg(ctx context.Context, latest *model.ConversationLatestMsg) error {
	filter := bson.M{
		"owner_user_id":   latest.OwnerUserID,
		"conversation_id": latest.ConversationID,
	}
	opts := options.UpdateOne().SetUpsert(true)
	_, err := m.latestMod.Collection.UpdateOne(ctx, filter, bson.M{"$set": latest}, opts)
	return err
}

func (m *defaultConversationModel) FindLatestMsg(ctx context.Context, owner, convID string) (*model.ConversationLatestMsg, error) {
	var latest model.ConversationLatestMsg
	filter := bson.M{
		"owner_user_id":   owner,
		"conversation_id": convID,
	}
	result, err := m.latestMod.Collection.FindOne(ctx, filter)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, ErrLatestMsgNotFound
		}
		return nil, err
	}
	if err := result.Decode(&latest); err != nil {
		return nil, err
	}
	return &latest, nil
}

func (m *defaultConversationModel) FindLatestMsgsByOwner(ctx context.Context, owner string, limit int) ([]*model.ConversationLatestMsg, error) {
	var latestMsgs []*model.ConversationLatestMsg
	opts := options.Find().SetSort(bson.M{"latest_msg_recv_time": -1})
	if limit > 0 {
		opts.SetLimit(int64(limit))
	}
	cursor, err := m.latestMod.Collection.Find(ctx, bson.M{"owner_user_id": owner}, opts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &latestMsgs); err != nil {
		return nil, err
	}
	return latestMsgs, nil
}

func (m *defaultConversationModel) DeleteLatestMsg(ctx context.Context, owner, convID string) error {
	filter := bson.M{
		"owner_user_id":   owner,
		"conversation_id": convID,
	}
	_, err := m.latestMod.Collection.DeleteOne(ctx, filter)
	return err
}
