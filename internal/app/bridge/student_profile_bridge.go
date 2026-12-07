package bridge

// 学工完整档案的读取桥（装配层）。
//
// 职责：把 identity store 的 GetStudentProfile 适配成
// identityuser.StudentProfileReader，让 user 子域不必 import store。
//
// 为什么需要这一层：user 子域只认「按学号读一份档案」这个能力，
// 而具体实现（PG、表名、列顺序）属于持久化细节。装配层做翻译，
// 两个子域互不 import——与 JiaowuSession 桥同一手法。

import (
	"context"

	identitystore "nongyu-backend-plus/internal/identity/store"
)

// StudentProfile 把 PGIdentityStore 的读取方法接成 user 侧接口。
type StudentProfile struct {
	store *identitystore.PGIdentityStore
}

// NewStudentProfile 构造读取桥。store 为 nil 时返回的桥每次都说「没有档案」，
// 让装配层可以无条件注入（本地内存模式下也能起服务）。
func NewStudentProfile(store *identitystore.PGIdentityStore) StudentProfile {
	return StudentProfile{store: store}
}

// FullStudentProfile 实现 identityuser.StudentProfileReader。
//
// 返回 (profile, missing, err)：missing=true 表示该用户还没同步过学工档案
// （正常态），与「读失败」区分开——前者前端显示「暂无」，后者应报错。
func (b StudentProfile) FullStudentProfile(ctx context.Context, studentNo string) (any, bool, error) {
	if b.store == nil {
		return nil, true, nil
	}
	p, err := b.store.GetStudentProfile(ctx, studentNo)
	if err != nil {
		return nil, false, err
	}
	if p == nil {
		return nil, true, nil
	}
	return p, false, nil
}
