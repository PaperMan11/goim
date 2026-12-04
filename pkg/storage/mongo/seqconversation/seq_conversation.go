package seqconversation

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/PaperMan11/goim/pkg/storage/model"
	"github.com/PaperMan11/goim/pkg/utils/timex"
	goredis "github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/stores/mon"
	"github.com/zeromicro/go-zero/core/syncx"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var (
	ErrSeqConversationNotFound = errors.New("seq conversation not found")
)

type SeqConversationModel interface {
	BatchGetConversationSeqs(ctx context.Context, conversationIDs []string) (map[string]*model.SeqConversation, error)
	GetSeqConversation(ctx context.Context, conversationID string) (*model.SeqConversation, error)
	GetConversationMaxSeq(ctx context.Context, conversationID string) (int64, error)
	GetConversationMinSeq(ctx context.Context, conversationID string) (int64, error)
	SetConversationMaxSeq(ctx context.Context, conversationID string, maxSeq int64) error
	SetConversationMinSeq(ctx context.Context, conversationID string, minSeq int64) error
}

type defaultSeqConversationModel struct {
	mod *mon.Model
}

func NewSeqConversationModel(mod *mon.Model, barrier syncx.SingleFlight, rdb goredis.UniversalClient, enableCache bool) SeqConversationModel {
	m := &defaultSeqConversationModel{
		mod: mod,
	}
	_ = m.ensureIndexes(context.Background())
	if !enableCache || rdb == nil {
		return m
	}
	return NewCachedSeqConversationModel(m, rdb, barrier)
}

// ensureIndexes 幂等建唯一索引 im_seq_conversations(conversation_id)。
// 写路径 SetConversationMaxSeq/MinSeq 已经是 UpdateOne upsert，唯一索引是最后一道防线。
func (s *defaultSeqConversationModel) ensureIndexes(ctx context.Context) error {
	idx := mongo.IndexModel{
		Keys:    bson.D{{Key: "conversation_id", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("uniq_seq_conversation_id"),
	}
	_, err := s.mod.Collection.Indexes().CreateOne(ctx, idx)
	return err
}

func (s *defaultSeqConversationModel) SetConversationMaxSeq(ctx context.Context, conversationID string, maxSeq int64) error {
	_, err := s.mod.UpdateOne(ctx, bson.M{"conversation_id": conversationID}, bson.M{
		// $max 防回退：重投/乱序写入旧批次时不得把 maxSeq 拉低
		"$max": bson.M{
			"max_seq": maxSeq,
		},
		"$set": bson.M{
			"updated_at": timex.Now(),
		},
		"$setOnInsert": bson.M{
			"conversation_id": conversationID,
			"min_seq":         1,
			"created_at":      timex.Now(),
		},
	}, options.UpdateOne().SetUpsert(true))
	return err
}

func (s *defaultSeqConversationModel) SetConversationMinSeq(ctx context.Context, conversationID string, minSeq int64) error {
	_, err := s.mod.UpdateOne(ctx, bson.M{"conversation_id": conversationID}, bson.M{
		"$set": bson.M{
			"min_seq":    minSeq,
			"updated_at": timex.Now(),
		},
		"$setOnInsert": bson.M{
			"conversation_id": conversationID,
			"max_seq":         1,
			"created_at":      timex.Now(),
		},
	}, options.UpdateOne().SetUpsert(true))
	return err
}

func (s *defaultSeqConversationModel) GetConversationMaxSeq(ctx context.Context, conversationID string) (int64, error) {
	var seq model.SeqConversation
	err := s.mod.FindOne(ctx, &seq, bson.M{"conversation_id": conversationID})
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return 0, ErrSeqConversationNotFound
		}
		return 0, err
	}
	return seq.MaxSeq, nil
}

func (s *defaultSeqConversationModel) GetConversationMinSeq(ctx context.Context, conversationID string) (int64, error) {
	var seq model.SeqConversation
	err := s.mod.FindOne(ctx, &seq, bson.M{"conversation_id": conversationID})
	if err != nil {
		return 0, err
	}
	return seq.MinSeq, nil
}

func (s *defaultSeqConversationModel) BatchGetConversationSeqs(ctx context.Context, conversationIDs []string) (map[string]*model.SeqConversation, error) {
	var seqs []*model.SeqConversation
	err := s.mod.Find(ctx, &seqs, bson.M{"conversation_id": bson.M{"$in": conversationIDs}})
	if err != nil {
		return nil, err
	}
	result := make(map[string]*model.SeqConversation)
	for _, seq := range seqs {
		result[seq.ConversationID] = seq
	}
	return result, nil
}

func (s *defaultSeqConversationModel) GetSeqConversation(ctx context.Context, conversationID string) (*model.SeqConversation, error) {
	var seq model.SeqConversation
	err := s.mod.FindOne(ctx, &seq, bson.M{"conversation_id": conversationID})
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, ErrSeqConversationNotFound
		}
		return nil, err
	}
	return &seq, nil
}
