package handler

import (
	"github.com/PaperMan11/goim/im-api/internal/handler/auth"
	"github.com/PaperMan11/goim/im-api/internal/handler/conversation"
	"github.com/PaperMan11/goim/im-api/internal/handler/group"
	"github.com/PaperMan11/goim/im-api/internal/handler/msg"
	"github.com/PaperMan11/goim/im-api/internal/handler/relation"
	"github.com/PaperMan11/goim/im-api/internal/handler/third"
	"github.com/PaperMan11/goim/im-api/internal/handler/user"
	"github.com/PaperMan11/goim/im-api/internal/middlewares"
	"github.com/PaperMan11/goim/im-api/internal/svc"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
)

func InitRoutes(svc *svc.ServiceContext) *gin.Engine {
	// 初始化路由
	r := gin.New()
	// gin v1.12 默认 ContextWithFallback=false，*gin.Context 的 Value() 不会回落到
	// c.Request.Context()。而 a2r.Call 正是把 *gin.Context 当 context.Context 传给 RPC，
	// 不开这个开关，otelgin 的 HTTP span 就传不到 gRPC 客户端拦截器，RPC span 会各自变成新根。
	// 打开后：gin 自己的 key 仍优先命中（operationID/userID 不受影响），未命中才回落到 Request 上下文。
	r.ContextWithFallback = true
	// HTTP 入口 span：必须放在最前面（最外层），这样 Logger/Recovery/Auth 的耗时都算在这个 span 里。
	// 服务名与配置里的 Telemetry.Name 保持一致；span 会写进 c.Request.Context()，
	// 而 gin.Context.Value 会回落到 Request.Context()，所以下游 a2r.Call(c, ...) 能自动继承父 span。
	// im-api 用的是裸 http.Server + gin（不是 go-zero rest），因此这里不存在重复打 span 的问题。
	r.Use(otelgin.Middleware("im-api"))
	r.Use(middlewares.Logger(), middlewares.Recovery())
	r.Use(middlewares.Cors())
	r.Use(middlewares.ParseOperationID, middlewares.Auth(svc))
	baseRoute := r.Group("/api/v1")

	auth.InitRoutes(baseRoute, svc)
	msg.InitRoutes(baseRoute, svc)
	user.InitRoutes(baseRoute, svc)
	group.InitRoutes(baseRoute, svc)
	relation.InitRoutes(baseRoute, svc)
	conversation.InitRoutes(baseRoute, svc)
	third.InitRoutes(baseRoute, svc)
	return r
}
