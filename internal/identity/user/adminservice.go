package user

// 本文件是**管理端用户管理**：列表、改角色、启停。
//
// 与 RegisterAdmin 里那条「按学号读画像」的区别：那个是只读查看，
// 这里是会改变用户权限与可用状态的写操作，门槛更严（见 adminRoleGuard）。
//
// ## 三条硬规矩
//
//  1. **谁也不能改自己**：管理员给自己降级会把自己锁在外面；
//     真正的「降级自己」应当由另一个管理员或直接改库完成。
//  2. **不能提权到「超过自己」**：admin 只能把别人设为 user，
//     只有 superuser 能设 admin / superuser。否则任一 admin 都能造出新的 superuser，
//     三档权限就退化成两档。
//  3. **不能停用自己 / 不能停用 superuser**（除 superuser 本人操作）。
//     这两条同样是防「把系统锁死」。

import (
	"context"
	"fmt"
	"strings"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

// UserAdminService 是管理端用户操作。
type UserAdminService struct {
	users    platform.UserRepo
	admin    platform.UserAdminRepo
	profiles platform.ProfileRepo
	// idCardBox 解密身份证密文；nil 表示未注入，此时超管也拿不到完整号。
	idCardBox platform.Cipher
	// audit 记敏感访问（可为 nil）。查身份证这类操作必须留痕，
	// 否则事后无法回答「谁在什么时候看了谁的身份证」。
	audit AuditFunc
}

// AuditFunc 记一条管理端敏感访问。
type AuditFunc func(action, target string)

// WithPII 注入解密能力与审计回调（装配层调用）。
//
// 分开成 setter 而不是加进 New 的签名：既有调用点（含测试）不必全改，
// 未注入时退化成「不返回身份证号」，而不是崩溃。
func (s *UserAdminService) WithPII(box platform.Cipher, audit AuditFunc) *UserAdminService {
	s.idCardBox = box
	s.audit = audit
	return s
}

// NewUserAdminService 构造管理端用户服务。
//
// admin 允许为 nil（内存实现或单测没有列表能力）：此时列表接口返回明确错误，
// 而不是空列表——空列表会让管理员误以为「系统里没有用户」。
func NewUserAdminService(users platform.UserRepo, admin platform.UserAdminRepo, profiles platform.ProfileRepo) *UserAdminService {
	return &UserAdminService{users: users, admin: admin, profiles: profiles}
}

// UserRow 是管理端列表的一行。
//
// 比弹窗里需要的字段略多：列表页要能直接看出「哪个学院的谁」，
// 否则翻 50 条还得逐个点开。
type UserRow struct {
	ID        int64  `json:"id"`
	StudentNo string `json:"studentNo"`
	Name      string `json:"name"`
	Role      int16  `json:"role"`
	Status    int16  `json:"status"`
	College   string `json:"college,omitempty"`
	Major     string `json:"major,omitempty"`
	ClassName string `json:"className,omitempty"`
	Grade     string `json:"grade,omitempty"`
	CreatedAt string `json:"createdAt"`
}

// ProfileView 是管理端看到的完整画像。
//
// 字段分两档（见 redact）：
//   - 基础档（admin 可见）：姓名/学院/专业/班级/年级/学号状态等；
//   - 敏感档（仅 superuser）：身份证号、电话、家庭地址、邮箱、QQ、生日。
type ProfileView struct {
	Name      string `json:"name"`
	Nickname  string `json:"nickname"`
	Gender    string `json:"gender,omitempty"`
	College   string `json:"college,omitempty"`
	Major     string `json:"major,omitempty"`
	ClassName string `json:"className,omitempty"`
	Grade     string `json:"grade,omitempty"`
	// 以下为学籍扩展（基础档）
	ExamNo           string `json:"examNo,omitempty"`
	StudyDuration    string `json:"studyDuration,omitempty"`
	EducationLevel   string `json:"educationLevel,omitempty"`
	NewMajor         string `json:"newMajor,omitempty"`
	NewClassName     string `json:"newClassName,omitempty"`
	EnrollmentStatus string `json:"enrollmentStatus,omitempty"`
	EnrollmentDate   string `json:"enrollmentDate,omitempty"`
	Nation           string `json:"nation,omitempty"`
	PoliticalStatus  string `json:"politicalStatus,omitempty"`
	Specialty        string `json:"specialty,omitempty"`
	AvatarURL        string `json:"avatarUrl,omitempty"`

	// ── 敏感档：仅 superuser 返回，其余角色一律留空 ──────────────
	// 完整身份证号（解密后）。解密失败或未注入密钥时为空，
	// 由 IDCardUnavailable 说明原因——绝不静默返回空让人以为「没录」。
	IDCard            string `json:"idCard,omitempty"`
	IDCardSuffix4     string `json:"idCardSuffix4,omitempty"`
	IDCardUnavailable string `json:"idCardUnavailable,omitempty"`
	PersonalPhone     string `json:"personalPhone,omitempty"`
	HomePhone         string `json:"homePhone,omitempty"`
	HomeAddress       string `json:"homeAddress,omitempty"`
	TrainStation      string `json:"trainStation,omitempty"`
	QQ                string `json:"qq,omitempty"`
	Email             string `json:"email,omitempty"`
	Birthday          string `json:"birthday,omitempty"`
}

// ListResult 是一页用户。
type ListResult struct {
	Items []UserRow `json:"items"`
	// NextAfterID 非 0 表示还有下一页；客户端把它作为 afterId 传回。
	NextAfterID int64 `json:"nextAfterId,omitempty"`
}

// List 返回一页用户。
func (s *UserAdminService) List(ctx context.Context, f ListQuery) (ListResult, error) {
	if s.admin == nil {
		return ListResult{}, fmt.Errorf("用户列表能力未配置")
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	filter := platform.UserListFilter{
		Keyword: strings.TrimSpace(f.Keyword),
		AfterID: f.AfterID,
		Limit:   limit + 1, // 多取一条用来判断「还有下一页」
	}
	if f.Role != nil {
		r := platform.Role(*f.Role)
		filter.Role = &r
	}
	if f.Status != nil {
		st := platform.UserStatus(*f.Status)
		filter.Status = &st
	}

	rows, err := s.admin.ListUsers(ctx, filter)
	if err != nil {
		return ListResult{}, fmt.Errorf("查询用户列表失败：%w", err)
	}

	out := ListResult{Items: make([]UserRow, 0, limit)}
	for i, it := range rows {
		if i >= limit {
			// 多取的那条说明还有下一页；不放进本页，只回游标。
			out.NextAfterID = rows[i-1].ID
			break
		}
		out.Items = append(out.Items, UserRow{
			ID: it.ID, StudentNo: it.StudentNo, Name: it.Name,
			Role: int16(it.Role), Status: int16(it.Status),
			College: it.College, Major: it.Major,
			ClassName: it.ClassName, Grade: it.Grade,
			CreatedAt: it.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		})
	}
	return out, nil
}

// ProfileOf 返回某用户的完整画像（按操作者角色分档）。
//
// 分档规则（安全边界，改前必读）：
//   - role < 2（普通管理员）：只回基础档（姓名/学院/专业/班级/年级/学籍）。
//     身份证、电话、家庭地址、邮箱、QQ、生日一律留空——这些是个人敏感信息，
//     普通管理员不该看到。
//   - role == 2（超级管理员）：额外回敏感档，**含解密的完整身份证号**。
//     该能力用于配合警方等合规场景。
//
// 审计：只要本次实际返回了身份证号，就记一条 admin_view_pii。
// 不记的话，事后无法回答「谁在什么时候看了谁的身份证」——而滥用权限查隐私
// 正是这类接口最大的风险。
func (s *UserAdminService) ProfileOf(ctx context.Context, actorID int64, actorRole platform.Role, targetID int64) (ProfileView, error) {
	p, err := s.profiles.ByUserID(ctx, targetID)
	if err != nil {
		if platform.IsNotFound(err) {
			// 画像还没建（用户刚注册没同步过学校档案）是正常态，不是错误。
			return ProfileView{}, nil
		}
		return ProfileView{}, fmt.Errorf("读取画像失败：%w", err)
	}

	v := ProfileView{
		Name: p.Name, Nickname: p.Nickname, Gender: p.Gender,
		College: p.College, Major: p.Major, ClassName: p.ClassName, Grade: p.Grade,
		ExamNo: p.ExamNo, StudyDuration: p.StudyDuration, EducationLevel: p.EducationLevel,
		NewMajor: p.NewMajor, NewClassName: p.NewClassName,
		EnrollmentStatus: p.EnrollmentStatus, EnrollmentDate: p.EnrollmentDate,
		Nation: p.Nation, PoliticalStatus: p.PoliticalStatus,
		Specialty: p.Specialty, AvatarURL: p.AvatarURL,
	}

	// 敏感档：非超管到此为止。
	if actorRole < platform.RoleSuperUser {
		return v, nil
	}

	v.IDCardSuffix4 = p.IDCardSuffix4
	v.PersonalPhone = p.PersonalPhone
	v.HomePhone = p.HomePhone
	v.HomeAddress = p.HomeAddress
	v.TrainStation = p.TrainStation
	v.QQ = p.QQ
	v.Email = p.Email
	v.Birthday = p.Birthday

	// 解密完整身份证号。失败不静默：用 IDCardUnavailable 说明原因，
	// 否则调用方会误以为「这个人没录身份证」。
	switch {
	case len(p.IDCardSealed) == 0:
		v.IDCardUnavailable = "该用户未录入身份证号"
	case s.idCardBox == nil:
		v.IDCardUnavailable = "服务未配置身份证解密密钥"
	default:
		plain, derr := s.idCardBox.Open(p.IDCardSealed)
		if derr != nil {
			// 错误文本不外泄（可能含密钥相关信息），只记结果。
			v.IDCardUnavailable = "身份证解密失败"
		} else {
			v.IDCard = string(plain)
			if s.audit != nil {
				s.audit("admin_view_pii", fmt.Sprintf("user:%d actor:%d", targetID, actorID))
			}
		}
	}
	return v, nil
}

// ListQuery 是列表的查询条件。
type ListQuery struct {
	Keyword string
	Role    *int16
	Status  *int16
	AfterID int64
	Limit   int
}

// SetRole 改某个用户的角色。
//
// actorRole 是**操作者自己的角色**，由 handler 从会话取，绝不来自请求体。
func (s *UserAdminService) SetRole(ctx context.Context, actorID int64, actorRole platform.Role, targetID int64, newRole platform.Role) error {
	if err := s.guardActorChange(actorID, actorRole, targetID, "改角色"); err != nil {
		return err
	}
	if !newRole.Valid() {
		return apperr.Errorf(apperr.CodeValidationFailed, "目标角色不合法")
	}
	// 提权上限：只有 superuser 能设 admin / superuser。
	if newRole >= platform.RoleAdmin && actorRole < platform.RoleSuperUser {
		return apperr.Errorf(apperr.CodeForbidden, "只有超级管理员可以授予管理员权限")
	}
	// 降级同样要防：admin 不能动另一个 admin（否则两个 admin 可以互相踢）。
	target, err := s.users.ByID(ctx, targetID)
	if err != nil {
		if platform.IsNotFound(err) {
			return apperr.Errorf(apperr.CodeNotFound, "用户不存在")
		}
		return fmt.Errorf("查询用户失败：%w", err)
	}
	if target.Role >= platform.RoleAdmin && actorRole < platform.RoleSuperUser {
		return apperr.Errorf(apperr.CodeForbidden, "只有超级管理员可以修改管理员角色")
	}
	if err := s.users.SetRole(ctx, targetID, newRole); err != nil {
		return fmt.Errorf("修改角色失败：%w", err)
	}
	return nil
}

// SetStatus 启停某个用户。
func (s *UserAdminService) SetStatus(ctx context.Context, actorID int64, actorRole platform.Role, targetID int64, active bool) error {
	if err := s.guardActorChange(actorID, actorRole, targetID, "启停用户"); err != nil {
		return err
	}
	target, err := s.users.ByID(ctx, targetID)
	if err != nil {
		if platform.IsNotFound(err) {
			return apperr.Errorf(apperr.CodeNotFound, "用户不存在")
		}
		return fmt.Errorf("查询用户失败：%w", err)
	}
	// 停用管理员需要 superuser；否则任一 admin 都能把别的 admin 停掉。
	if !active && target.Role >= platform.RoleAdmin && actorRole < platform.RoleSuperUser {
		return apperr.Errorf(apperr.CodeForbidden, "只有超级管理员可以停用管理员")
	}
	status := platform.UserActive
	if !active {
		status = platform.UserDisabled
	}
	if err := s.users.SetStatus(ctx, targetID, status); err != nil {
		return fmt.Errorf("修改用户状态失败：%w", err)
	}
	return nil
}

// guardActorChange 是所有「改变他人账号」动作的公共前置检查。
func (s *UserAdminService) guardActorChange(actorID int64, actorRole platform.Role, targetID int64, action string) error {
	if actorID <= 0 {
		return apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	if targetID <= 0 {
		return apperr.Errorf(apperr.CodeValidationFailed, "目标用户 id 不合法")
	}
	if actorID == targetID {
		// 不允许对自己做这类操作：管理员把自己降级/停用会把自己锁在外面。
		return apperr.Errorf(apperr.CodeForbidden, "不能对自己执行%s，请由其他管理员操作", action)
	}
	if !actorRole.Valid() || actorRole < platform.RoleAdmin {
		return apperr.Errorf(apperr.CodeForbidden, "需要管理员权限")
	}
	return nil
}
