package svc

import (
	"github.com/PaperMan11/goim/im-rpc/auth/internal/config"
	"github.com/PaperMan11/goim/pkg/authverify"
	"github.com/PaperMan11/goim/pkg/cachex"
	_ "github.com/PaperMan11/goim/pkg/lb/iphash"
	"github.com/PaperMan11/goim/pkg/localcache"
	userServiceCache "github.com/PaperMan11/goim/pkg/rpccache/userservice"
	"github.com/PaperMan11/goim/pkg/rpcclient"
	"github.com/PaperMan11/goim/pkg/rpcclient/msggatewayservice"
	"github.com/PaperMan11/goim/pkg/rpcclient/userservice"
	"github.com/PaperMan11/goim/pkg/rpcinterceptors/clientinterceptors"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
	"github.com/PaperMan11/goim/pkg/storage/token"
	"github.com/zeromicro/go-zero/zrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type ServiceContext struct {
	Config     config.Config
	TokenStore token.TokenStore

	AuthVerify authverify.AuthVerifyService

	UserService       userServiceCache.UserServiceWrapperCache
	MsgGatewayService msggatewayservice.MsgGatewayService

	LocalCache localcache.LocalCache
}

func NewServiceContext(c config.Config) *ServiceContext {
	// 启动时硬性校验 AdminSecret，防止空 secret 陷阱（ConstantTimeCompare("","")==1）
	// 以及过短密钥被暴力猜测。长度 ≥16 字符。
	if len(c.AdminSecret) < 16 {
		panic("auth.rpc: AdminSecret must be at least 16 characters long for get_admin_token; refusing to start")
	}

	redisCli := sredis.MustNewRedis(c.Redis.RedisConf)

	clientOpts := []zrpc.ClientOption{
		zrpc.WithDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		// zrpc.WithDialOption(grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"round_robin":{}}]}`)),
		zrpc.WithDialOption(grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"iphash"}`)),
		zrpc.WithUnaryClientInterceptor(clientinterceptors.ClientContextInterceptor()),
	}
	userClient := rpcclient.MustNewClient(c.UserRpc.RpcClientConf, clientOpts...)
	msgGatewayClient := rpcclient.MustNewClient(c.MsgGatewayRpc.RpcClientConf, clientOpts...)

	localCache := localcache.MustNewLocalCache(c.LocalCacheConf, redisCli)
	localCache.Start()

	// rpc client
	var (
		userService             userservice.UserService
		userServiceWrapperCache userServiceCache.UserServiceWrapperCache
	)
	userService = userservice.NewUserService(userClient)
	userServiceWrapperCache = userServiceCache.NewUserServiceWrapperCache(userService, cachex.New(localCache, redisCli, c.Cachex), c.UserRpc.EnableCache)

	return &ServiceContext{
		Config:            c,
		TokenStore:        token.NewRedisStore(redisCli),
		AuthVerify:        authverify.NewAuthVerify(userServiceWrapperCache),
		UserService:       userServiceWrapperCache,
		MsgGatewayService: msggatewayservice.NewMsgGatewayService(msgGatewayClient),
	}
}

func (sc *ServiceContext) Close() error {
	if sc.TokenStore != nil {
		sc.TokenStore.Close()
	}

	if sc.LocalCache != nil {
		sc.LocalCache.Close()
	}
	return nil
}
