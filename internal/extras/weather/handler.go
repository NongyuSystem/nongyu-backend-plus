package weather

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

// BasePath 是天气查询路径。客户端按校区查：GET /weather?campus=yaan。
const BasePath = "/weather"

// RegisterSession 挂载需会话的天气路由。
//
// 装配层把它挂在与 apikey 取用相同的 sessionGroup（ScopeApp + RevocableAuth），
// 未登录不可调——与「所有业务都要认证」的全仓口径一致。
func RegisterSession(r gin.IRouter, svc *Service) {
	r.GET(BasePath, currentHandler(svc))
}

func currentHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		w, err := svc.Current(c.Request.Context(), c.Query("campus"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, w)
	}
}
