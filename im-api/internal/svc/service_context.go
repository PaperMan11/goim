package svc

import (
	"github.com/PaperMan11/goim/im-api/internal/config"
	"github.com/PaperMan11/goim/pkg/cachex"
	"github.com/PaperMan11/goim/pkg/localcache"
	authserviceCache "github.com/PaperMan11/goim/pkg/rpccache/authservice"
	convServiceCache "github.com/PaperMan11/goim/pkg/rpccache/conversationservice"
	groupServiceCache "github.com/PaperMan11/goim/pkg/rpccache/groupservice"
	msgServiceCache "github.com/PaperMan11/goim/pkg/rpccache/msgservice"
	relationServiceCache "github.com/PaperMan11/goim/pkg/rpccache/relationservice"
	userServiceCache "github.com/PaperMan11/goim/pkg/rpccache/userservice"
	"github.com/PaperMan11/goim/pkg/rpcclient"
	"github.com/PaperMan11/goim/pkg/rpcclient/authservice"
	convservice "github.com/PaperMan11/goim/pkg/rpcclient/conversationservice"
	groupservice "github.com/PaperMan11/goim/pkg/rpcclient/groupservice"
	msgservice "github.com/PaperMan11/goim/pkg/rpcclient/msgservice"
	relationservice "github.com/PaperMan11/goim/pkg/rpcclient/relationservice"
	thirdservice "github.com/PaperMan11/goim/pkg/rpcclient/thirdservice"
	"github.com/PaperMan11/goim/pkg/rpcclient/userservice"
	"github.com/PaperMan11/goim/pkg/rpcinterceptors/clientinterceptors"
	"github.com/zeromicro/go-zero/zrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
	"github.com/redis/go-redis/v9"
)

type ServiceContext struct {
	Config     config.Config
	RedisCli   redis.UniversalClient
	LocalCache localcache.LocalCache

	// rpc clients
	UserService     userservice.UserService
	ConvService     convservice.ConversationService
	RelationService relationservice.RelationService
	GroupService    groupservice.GroupService
	MsgService      msgservice.MsgService
	AuthService     authservice.AuthService
	ThirdService    thirdservice.ThirdService
}

func NewServiceContext(c config.Config) *ServiceContext {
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
		msgServiceWrapperCache      msgServiceCache.MsgServiceWrapperCache
		authService                 authservice.AuthService
		authServiceWrapperCache     authserviceCache.AuthServiceWrapperCache
		thirdService                thirdservice.ThirdService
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
	if c.AuthRpc.Stub {
		authService = authservice.NewStubAuthService()
	} else {
		authService = authservice.NewAuthService(rpcclient.MustNewClient(c.AuthRpc.RpcClientConf, clientOpts...))
	}
	if c.ThirdRpc.Stub {
		thirdService = thirdservice.NewStubThirdService()
	} else {
		thirdService = thirdservice.NewThirdService(rpcclient.MustNewClient(c.ThirdRpc.RpcClientConf, clientOpts...))
	}
	redisCli := sredis.MustNewRedis(c.Redis)
	localCache := localcache.MustNewLocalCache(c.LocalCacheConf, redisCli)
	localCache.Start()
	cx := cachex.New(localCache, redisCli, c.Cachex)

	userServiceWrapperCache = userServiceCache.NewUserServiceWrapperCache(userService, cx, c.UserRpc.EnableCache)
	convServiceWrapperCache = convServiceCache.NewConversationServiceWrapperCache(convService, cx, c.ConvRpc.EnableCache)
	relationServiceWrapperCache = relationServiceCache.NewRelationServiceWrapperCache(relationService, cx, c.RelationRpc.EnableCache)
	groupServiceWrapperCache = groupServiceCache.NewGroupServiceWrapperCache(groupService, cx, c.GroupRpc.EnableCache)
	msgServiceWrapperCache = msgServiceCache.NewMsgServiceWrapperCache(msgService, cx, c.MsgRpc.EnableCache)
	authServiceWrapperCache = authserviceCache.NewAuthServiceWrapperCache(authService, cx, c.AuthRpc.EnableCache)
	// authVerifier := authverify.NewAuthVerify(userServiceWrapperCache)

	return &ServiceContext{
		Config:     c,
		RedisCli:   redisCli,
		LocalCache: localCache,

		// rpc clients
		UserService:     userServiceWrapperCache,
		ConvService:     convServiceWrapperCache,
		RelationService: relationServiceWrapperCache,
		GroupService:    groupServiceWrapperCache,
		MsgService:      msgServiceWrapperCache,
		AuthService:     authServiceWrapperCache,
		ThirdService:    thirdService,
	}
}

func (sc *ServiceContext) Close() error {
	if sc.LocalCache != nil {
		sc.LocalCache.Close()
	}
	return nil
}
