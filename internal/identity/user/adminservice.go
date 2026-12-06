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
}

// NewUserAdminService 构造管理端用户服务。
//
// admin 允许为 nil（内存实现或单测没有列表能力）：此时列表接口返回明确错误，
// 而不是空列表——空列表会让管理员误以为「系统里没有用户」。
func NewUserAdminService(users platform.UserRepo, admin platform.UserAdminRepo, profiles platform.ProfileRepo) *UserAdminService {
	return &UserAdminService{users: users, admin: admin, profiles: profiles}
}

// UserRow 是管理端列表的一行。
type UserRow struct {
	ID        int64  `json:"id"`
	StudentNo string `json:"studentNo"`
	Name      string `json:"name"`
	Role      int16  `json:"role"`
	Status    int16  `json:"status"`
	CreatedAt string `json:"createdAt"`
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
			CreatedAt: it.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		})
	}
	return out, nil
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
