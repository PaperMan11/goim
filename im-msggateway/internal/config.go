package internal

import (
	"github.com/PaperMan11/goim/pkg/cachex"
	"github.com/PaperMan11/goim/pkg/localcache"
	"github.com/PaperMan11/goim/pkg/loginstrategy"
	"github.com/PaperMan11/goim/pkg/rpcclient"
	storagemongo "github.com/PaperMan11/goim/pkg/storage/mongo"
	"github.com/zeromicro/go-zero/zrpc"
)

type MsgGatewayConfig struct {
	HubServerConf
	WsServer WsServerConf
	AuthRpc  rpcclient.RpcConf
	UserRpc  rpcclient.RpcConf
	MsgRpc   rpcclient.RpcConf
	PushRpc  rpcclient.RpcConf
}

type HubServerConf struct {
	zrpc.RpcServerConf
	LocalCacheConf localcache.CacheConfig
	Cachex         cachex.Config
	Mongo          storagemongo.MongoConf
}

type WsServerConf struct {
	Host       string `json:",default=0.0.0.0"`
	Port       int    `json:",default=50003"`
	MaxConns   int64  `json:",default=1024096"`
	MaxMsgSize int64  `json:",default=1024096"` // 最大消息大小
	WriteWait  int64  `json:",default=10"`      // 写入超时时间
	PongWait   int64  `json:",default=60"`      // 读取超时时间
	PingPeriod int64  `json:",default=5"`       // 心跳周期
	// StatusHeartbeatSeconds 在线状态续期周期（秒）：定期把本网关存活连接的用户状态
	// 重新写回 user-rpc，刷新 last_seen_at / Redis score。<=0 关闭。
	StatusHeartbeatSeconds int64 `json:",default=30"`
	// MsgTraceSample 消息级 span 采样比例（0~1）。0 = 关闭（默认）：
	// 连接级事件（握手/鉴权/上线/断连）始终埋点，消息级只在排障时按比例开启。
	// 实际导出量 ≈ Telemetry.Sampler（连接采样率） × MsgTraceSample。
	MsgTraceSample float64 `json:",default=0"`
	EnableAuth     bool    `json:",default=true"` // 是否开启认证，默认开启
	LoginStrategy  LoginStrategyConf
}

type LoginStrategyConf = loginstrategy.LoginStrategyConf
