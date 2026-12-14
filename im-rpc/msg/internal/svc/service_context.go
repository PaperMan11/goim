package svc

import (
	"context"
	"errors"

	"github.com/PaperMan11/goim/im-rpc/msg/internal/config"
	"github.com/PaperMan11/goim/pkg/authverify"
	"github.com/PaperMan11/goim/pkg/cachex"
	_ "github.com/PaperMan11/goim/pkg/lb/iphash"
	"github.com/PaperMan11/goim/pkg/localcache"
	queuex "github.com/PaperMan11/goim/pkg/queue"
	kafkax "github.com/PaperMan11/goim/pkg/queue/kafka"
	convServiceCache "github.com/PaperMan11/goim/pkg/rpccache/conversationservice"
	groupServiceCache "github.com/PaperMan11/goim/pkg/rpccache/groupservice"
	relationServiceCache "github.com/PaperMan11/goim/pkg/rpccache/relationservice"
	userServiceCache "github.com/PaperMan11/goim/pkg/rpccache/userservice"
	"github.com/PaperMan11/goim/pkg/rpcclient"
	convservice "github.com/PaperMan11/goim/pkg/rpcclient/conversationservice"
	groupservice "github.com/PaperMan11/goim/pkg/rpcclient/groupservice"
	msgservice "github.com/PaperMan11/goim/pkg/rpcclient/msgservice"
	relationservice "github.com/PaperMan11/goim/pkg/rpcclient/relationservice"
	"github.com/PaperMan11/goim/pkg/rpcinterceptors/clientinterceptors"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/PaperMan11/goim/pkg/rpcclient/userservice"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"

	"github.com/PaperMan11/goim/pkg/msgdispatcher"
	"github.com/PaperMan11/goim/pkg/storage/model"
	msgModel "github.com/PaperMan11/goim/pkg/storage/mongo/msg"
	seqConversationModel "github.com/PaperMan11/goim/pkg/storage/mongo/seqconversation"
	seqUserModel "github.com/PaperMan11/goim/pkg/storage/mongo/sequser"
	allocator "github.com/PaperMan11/goim/pkg/storage/redis/allocator"
	"github.com/zeromicro/go-zero/core/stores/mon"
	"github.com/zeromicro/go-zero/core/syncx"
	"github.com/zeromicro/go-zero/zrpc"
)

type ServiceContext struct {
	Config config.Config

	AuthVerifier        authverify.AuthVerifyService
	MsgTransferProducer queuex.Producer
	MsgPushProducer     queuex.Producer
	LocalCache          localcache.LocalCache
	RedisClient         redis.UniversalClient
	SingleFlight        syncx.SingleFlight

	// seq allocator
	SeqAllocator allocator.SeqAllocator
	// notification dispatcher
	NotificationSender msgdispatcher.MsgDispatcher
	// mongo models
	MsgModel             msgModel.MsgModel
	SeqUserModel         seqUserModel.SeqUserModel
	SeqConversationModel seqConversationModel.SeqConversationModel

	// rpc clients
	UserService     userservice.UserService
	ConvService     convservice.ConversationService
	RelationService relationservice.RelationService
	GroupService    groupservice.GroupService
	MsgService      msgservice.MsgService
}

func NewServiceContext(c config.Config) *ServiceContext {
	redisCli := sredis.MustNewRedis(c.Redis.RedisConf)
	localCache := localcache.MustNewLocalCache(c.LocalCacheConf, redisCli)
	localCache.Start()
	cx := cachex.New(localCache, redisCli, c.Cachex)

	singleFlight := syncx.NewSingleFlight()

	// mongo
	msgMongo := mon.MustNewModel(c.Mongo.Uri, c.Mongo.Database, model.CollectionMessage)
	convSeqMongo := mon.MustNewModel(c.Mongo.Uri, c.Mongo.Database, model.CollectionSeqConversation)
	userSeqMongo := mon.MustNewModel(c.Mongo.Uri, c.Mongo.Database, model.CollectionSeqUser)
	newMsgModel := msgModel.NewMsgModel(msgMongo, singleFlight, redisCli, c.Mongo.EnableCache)
	newSeqUserModel := seqUserModel.NewSeqUserModel(userSeqMongo, singleFlight, redisCli, c.Mongo.EnableCache)
	newSeqConversationModel := seqConversationModel.NewSeqConversationModel(convSeqMongo, singleFlight, redisCli, c.Mongo.EnableCache)

	clientOpts := []zrpc.ClientOption{
		zrpc.WithDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		// zrpc.WithDialOption(grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"round_robin":{}}]}`)),
		zrpc.WithDialOption(grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"iphash"}`)),
		zrpc.WithUnaryClientInterceptor(clientinterceptors.ClientContextInterceptor()),
	}
	// rpc clients
	var (
		userService                 userservice.UserService
		userServiceWrapperCache     userServiceCache.UserServiceWrapperCache
		convService                 convservice.ConversationService
		convServiceWrapperCache     convServiceCache.ConversationServiceWrapperCache
		relationService             relationservice.RelationService
		relationServiceWrapperCache relationServiceCache.RelationServiceWrapperCache
		groupService                groupservice.GroupService
		groupServiceWrapperCache    groupServiceCache.GroupServiceWrapperCache
		msgService                  msgservice.MsgService
		// msgServiceWrapperCache      msgServiceCache.MsgServiceWrapperCache
	)
	if c.UserRpc.Stub {
		userService = userservice.NewStubUserService()
	} else {
		userService = userservice.NewUserService(rpcclient.MustNewClient(c.UserRpc.RpcClientConf, clientOpts...))
	}
	if c.ConvRpc.Stub {
		convService = convservice.NewStubConversationService()
	} else {
		convService = convservice.NewConversationService(rpcclient.MustNewClient(c.ConvRpc.RpcClientConf, clientOpts...))
	}
	if c.RelationRpc.Stub {
		relationService = relationservice.NewStubRelationService()
	} else {
		relationService = relationservice.NewRelationService(rpcclient.MustNewClient(c.RelationRpc.RpcClientConf, clientOpts...))
	}
	if c.GroupRpc.Stub {
		groupService = groupservice.NewStubGroupService()
	} else {
		groupService = groupservice.NewGroupService(rpcclient.MustNewClient(c.GroupRpc.RpcClientConf, clientOpts...))
	}
	if c.MsgRpc.Stub {
		msgService = msgservice.NewStubMsgService()
	} else {
		msgService = msgservice.NewMsgService(rpcclient.MustNewClient(c.MsgRpc.RpcClientConf, clientOpts...))
	}

	userServiceWrapperCache = userServiceCache.NewUserServiceWrapperCache(userService, cx, c.UserRpc.EnableCache)
	authVerifier := authverify.NewAuthVerify(userServiceWrapperCache)
	convServiceWrapperCache = convServiceCache.NewConversationServiceWrapperCache(convService, cx, c.ConvRpc.EnableCache)
	relationServiceWrapperCache = relationServiceCache.NewRelationServiceWrapperCache(relationService, cx, c.RelationRpc.EnableCache)
	groupServiceWrapperCache = groupServiceCache.NewGroupServiceWrapperCache(groupService, cx, c.GroupRpc.EnableCache)

	// msg transfer producer：按会话 key 哈希分区，保证同会话消息在 msgtransfer 串行消费
	msgTransferProducer := kafkax.MustNewProducer(c.MsgTransferProducer, kafkax.WithHashBalancer())
	// msg push producer：用户消息同步落库成功后投递 push topic（携带 seq），按会话 key 分区
	msgPushProducer := kafkax.MustNewProducer(c.MsgPushProducer, kafkax.WithHashBalancer())

	// seq allocator
	seqAllocator := allocator.MustNewRedisSeqAllocator(redisCli, allocator.WithGetMaxSeqFn(func(ctx context.Context, conversationID string) (int64, error) {
		seqStart, err := newSeqConversationModel.GetConversationMaxSeq(ctx, conversationID)
		if errors.Is(err, seqConversationModel.ErrSeqConversationNotFound) {
			return 0, nil
		} else if err != nil {
			return 0, err
		}
		return seqStart, nil
	}))

	// notification dispatcher
	notificationSender := msgdispatcher.NewMsgDispatcher(msgService)

	return &ServiceContext{
		Config:               c,
		LocalCache:           localCache,
		RedisClient:          redisCli,
		SingleFlight:         singleFlight,
		AuthVerifier:         authVerifier,
		MsgTransferProducer:  msgTransferProducer,
		MsgPushProducer:      msgPushProducer,
		MsgModel:             newMsgModel,
		SeqUserModel:         newSeqUserModel,
		SeqConversationModel: newSeqConversationModel,
		SeqAllocator:         seqAllocator,
		NotificationSender:   notificationSender,

		UserService:     userServiceWrapperCache,
		ConvService:     convServiceWrapperCache,
		RelationService: relationServiceWrapperCache,
		GroupService:    groupServiceWrapperCache,
		MsgService:      msgService,
	}
}

func (sc *ServiceContext) Close() error {
	if sc.LocalCache != nil {
		sc.LocalCache.Close()
	}
	if sc.RedisClient != nil {
		sc.RedisClient.Close()
	}
	return nil
}
