package app

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/app/profilecache"
	"nongyu-backend-plus/internal/content/announcement"
	"nongyu-backend-plus/internal/server"
)

// newAnnouncementViewerOf 构造公告读者视图解析函数：
// 未登录只看全员公告；已登录但取不到学院/年级时留空（fail-closed，避免误命中定向公告）。
func newAnnouncementViewerOf(resolve profilecache.Resolver) func(*gin.Context) announcement.Viewer {
	return func(c *gin.Context) announcement.Viewer {
		userID, ok := server.CurrentUserID(c)
		if !ok || userID == 0 {
			return announcement.Viewer{}
		}
		role, _ := server.CurrentRole(c)
		v := announcement.Viewer{
			Authenticated: true,
			Role:          role,
		}
		if resolve != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 800*time.Millisecond)
			defer cancel()
			if brief, ok := resolve(ctx, userID); ok {
				v.College = brief.College
				v.Grade = brief.Grade
			}
		}
		return v
	}
}

// announcementUserIDOf 取当前会话用户 id，供公告域记审计用。
func announcementUserIDOf(c *gin.Context) (int64, bool) {
	return server.CurrentUserID(c)
}
