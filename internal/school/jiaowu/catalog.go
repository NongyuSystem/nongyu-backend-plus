package jiaowu

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

const (
	// MaxCatalogSyncBatch 限制单次批量同步开课目录的条数，防超大请求打爆内存。
	MaxCatalogSyncBatch = 5000
	// DefaultCatalogLimit / MaxCatalogLimit 控制目录分页查询大小。
	DefaultCatalogLimit = 50
	MaxCatalogLimit     = 200
)

// CatalogCourse 表示一条全校共享的开课目录静态/快照记录。
//
// 严格不包含 kai / temp / bianhao / actionUrl 等动态操作 token：
// 那些 token 每次请求都会变化，提交选课时必须由客户端用自己的教务会话实时获取。
type CatalogCourse struct {
	Semester         string    `json:"semester"`
	Category         string    `json:"category,omitempty"`
	CourseCode       string    `json:"courseCode"`
	CourseNumber     string    `json:"courseNumber,omitempty"`
	Department       string    `json:"department,omitempty"`
	CourseIDWithName string    `json:"courseIdWithName,omitempty"`
	CourseName       string    `json:"courseName"`
	CourseType       string    `json:"courseType,omitempty"`
	Classroom        string    `json:"classroom,omitempty"`
	ScheduleTime     string    `json:"scheduleTime,omitempty"`
	WeekRange        string    `json:"weekRange,omitempty"`
	Credits          string    `json:"credits,omitempty"`
	LectureHours     string    `json:"lectureHours,omitempty"`
	LabHours         string    `json:"labHours,omitempty"`
	PracticeHours    string    `json:"practiceHours,omitempty"`
	TotalHours       string    `json:"totalHours,omitempty"`
	Teacher          string    `json:"teacher,omitempty"`
	PlannedCount     int       `json:"plannedCount"`
	SelectedCount    int       `json:"selectedCount"`
	RemainingCount   int       `json:"remainingCount"`
	PreferredMajor   string    `json:"preferredMajor,omitempty"`
	IsLocked         bool      `json:"isLocked"`
	Campus           string    `json:"campus,omitempty"`
	CourseCategory   string    `json:"courseCategory,omitempty"`
	CourseSystem     string    `json:"courseSystem,omitempty"`
	ScheduleType     string    `json:"scheduleType,omitempty"`
	IsSingleLab      bool      `json:"isSingleLab"`
	SyncedAt         time.Time `json:"syncedAt"`
}

// CatalogQuery 描述全校开课目录的分页筛选条件。
type CatalogQuery struct {
	Semester      string
	Keyword       string
	Campus        string
	Category      string
	CourseType    string
	OnlyAvailable bool
	Page          int
	Limit         int
}

// CatalogPage 是分页查询结果。
type CatalogPage struct {
	Semester string          `json:"semester"`
	Total    int             `json:"total"`
	Page     int             `json:"page"`
	Limit    int             `json:"limit"`
	SyncedAt string          `json:"syncedAt,omitempty"`
	Items    []CatalogCourse `json:"items"`
}

// CatalogMeta 描述筛选面板所需的元数据。
type CatalogMeta struct {
	Semester    string   `json:"semester"`
	Semesters   []string `json:"semesters"`
	Campuses    []string `json:"campuses"`
	Categories  []string `json:"categories"`
	CourseTypes []string `json:"courseTypes"`
	Total       int      `json:"total"`
	SyncedAt    string   `json:"syncedAt,omitempty"`
}

// CatalogSyncInput 是管理端批量同步开课目录的请求体。
type CatalogSyncInput struct {
	Semester        string          `json:"semester"`
	ReplaceSemester bool            `json:"replaceSemester,omitempty"`
	Items           []CatalogCourse `json:"items"`
}

// CatalogSyncResult 是管理端同步结果。
type CatalogSyncResult struct {
	Semester string `json:"semester"`
	Accepted int    `json:"accepted"`
	SyncedAt string `json:"syncedAt"`
}

// CatalogRepo 是全校开课目录的持久化接口（内存与 PG 两套实现放 store/）。
type CatalogRepo interface {
	UpsertBatch(ctx context.Context, semester string, items []CatalogCourse, replaceSemester bool, now time.Time) (int, error)
	Query(ctx context.Context, q CatalogQuery) (CatalogPage, error)
	Meta(ctx context.Context, semester string) (CatalogMeta, error)
}

// BindCatalogRepo 注入全校开课目录仓储。
func (s *Service) BindCatalogRepo(repo CatalogRepo) {
	s.catalog = repo
}

// RegisterCatalog 挂载 App 侧全学生共享开课目录只读端点（受全局签名 + 会话中间件约束）。
func RegisterCatalog(r gin.IRouter, svc *Service) {
	r.GET("/school/jiaowu/catalog", catalogListHandler(svc))
	r.GET("/school/jiaowu/catalog/meta", catalogMetaHandler(svc))
}

// RegisterCatalogAdmin 挂载管理端开课目录同步端点（adminGroup）。
func RegisterCatalogAdmin(r gin.IRouter, svc *Service) {
	r.POST("/admin/jiaowu/catalog/sync", catalogSyncHandler(svc))
}

func catalogListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.catalog == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "开课目录存储未启用"))
			return
		}
		page := parsePositiveIntOrDefault(c.Query("page"), 1)
		limit := parsePositiveIntOrDefault(c.Query("limit"), DefaultCatalogLimit)
		if limit > MaxCatalogLimit {
			limit = MaxCatalogLimit
		}
		onlyAvailRaw := strings.ToLower(strings.TrimSpace(c.Query("onlyAvailable")))
		onlyAvail := onlyAvailRaw == "1" || onlyAvailRaw == "true"

		res, err := svc.catalog.Query(c.Request.Context(), CatalogQuery{
			Semester:      strings.TrimSpace(c.Query("semester")),
			Keyword:       strings.TrimSpace(c.Query("q")),
			Campus:        strings.TrimSpace(c.Query("campus")),
			Category:      strings.TrimSpace(c.Query("category")),
			CourseType:    strings.TrimSpace(c.Query("courseType")),
			OnlyAvailable: onlyAvail,
			Page:          page,
			Limit:         limit,
		})
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if res.Items == nil {
			res.Items = []CatalogCourse{}
		}
		c.JSON(http.StatusOK, res)
	}
}

func catalogMetaHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.catalog == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "开课目录存储未启用"))
			return
		}
		meta, err := svc.catalog.Meta(c.Request.Context(), strings.TrimSpace(c.Query("semester")))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if meta.Semesters == nil {
			meta.Semesters = []string{}
		}
		if meta.Campuses == nil {
			meta.Campuses = []string{}
		}
		if meta.Categories == nil {
			meta.Categories = []string{}
		}
		if meta.CourseTypes == nil {
			meta.CourseTypes = []string{}
		}
		c.JSON(http.StatusOK, meta)
	}
}

func catalogSyncHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.catalog == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "开课目录存储未启用"))
			return
		}
		var in CatalogSyncInput
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体 JSON 非法：%v", err))
			return
		}
		semester := strings.TrimSpace(in.Semester)
		if semester == "" {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "semester 不能为空"))
			return
		}
		if len(in.Items) > MaxCatalogSyncBatch {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge,
				"单次同步最多 %d 条，当前 %d 条", MaxCatalogSyncBatch, len(in.Items)))
			return
		}

		cleaned := make([]CatalogCourse, 0, len(in.Items))
		for i, item := range in.Items {
			code := strings.TrimSpace(item.CourseCode)
			name := strings.TrimSpace(item.CourseName)
			if code == "" || name == "" {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed,
					"第 %d 条记录缺少 courseCode 或 courseName", i+1))
				return
			}
			item.Semester = semester
			item.CourseCode = code
			item.CourseName = name
			item.Category = strings.TrimSpace(item.Category)
			item.CourseNumber = strings.TrimSpace(item.CourseNumber)
			item.Department = strings.TrimSpace(item.Department)
			item.CourseIDWithName = strings.TrimSpace(item.CourseIDWithName)
			item.CourseType = strings.TrimSpace(item.CourseType)
			item.Classroom = strings.TrimSpace(item.Classroom)
			item.ScheduleTime = strings.TrimSpace(item.ScheduleTime)
			item.WeekRange = strings.TrimSpace(item.WeekRange)
			item.Teacher = strings.TrimSpace(item.Teacher)
			item.Campus = strings.TrimSpace(item.Campus)
			item.PreferredMajor = strings.TrimSpace(item.PreferredMajor)
			item.CourseCategory = strings.TrimSpace(item.CourseCategory)
			item.CourseSystem = strings.TrimSpace(item.CourseSystem)
			item.ScheduleType = strings.TrimSpace(item.ScheduleType)
			cleaned = append(cleaned, item)
		}

		now := time.Now().UTC()
		if svc.clock != nil {
			now = svc.clock.Now().UTC()
		}
		accepted, err := svc.catalog.UpsertBatch(c.Request.Context(), semester, cleaned, in.ReplaceSemester, now)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, CatalogSyncResult{
			Semester: semester,
			Accepted: accepted,
			SyncedAt: now.Format(time.RFC3339),
		})
	}
}

func parsePositiveIntOrDefault(raw string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return def
	}
	return n
}
