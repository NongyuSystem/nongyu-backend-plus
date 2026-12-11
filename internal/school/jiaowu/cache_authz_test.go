package jiaowu

// 审核发现的越权修复的回归测试。
//
// 两条缺陷，都属「读路径做了校验、写路径漏了同一判断」的同一类错误：
//
//  H1 公共缓存写入：8 个公共类型共用全局键 `public:<dt>`，不带 userID。
//     若不拦，任意学生提交一份形状合法的回传体就能覆盖全校共享缓存。
//     CacheInvalidate 早就判了 IsPublicDataType，CacheSubmit 漏了。
//
//  H2 凭据下发：公共类走了「服务端代取 + 把池账号网关票给客户端」，
//     而 VPNTicket 是管理员的 WebVPN 长期身份凭据。
//
// 这里锁住「公共类不接受客户端写入」。

import (
	"context"
	"errors"
	"testing"
)

// 公共类型全部应被 CacheSubmit 拒绝。
func TestCacheSubmit_RejectsPublicDataTypes(t *testing.T) {
	_, svc, _, _ := newCacheTestServer(t, "student-1")
	ctx := context.Background()

	// 覆盖全部 8 个公共类型：漏掉任何一个都是一条可被利用的写入通道。
	publicTypes := []DataType{
		DataTypeNotice, DataTypeTeachingNotice, DataTypeCompetition,
		DataTypeKaike, DataTypeClassroomInfo, DataTypeTeacherInfo,
		DataTypeTeacherCourse, DataTypeClassroomCourse,
	}
	for _, dt := range publicTypes {
		// 先确认它确实是公共类，否则这条测试会「因为有别的原因被拒」而假通过。
		if !IsPublicDataType(dt) {
			t.Fatalf("%s 应变 IsPublicDataType 认定为公共类", dt)
		}
		_, err := svc.CacheSubmit(ctx, "student-1", dt, []byte(`{"schemaVersion":1,"success":true,"payload":{}}`))
		if err == nil {
			t.Errorf("%s：公共类必须拒绝客户端回传（否则可覆盖全校缓存）", dt)
			continue
		}
		if !errors.Is(err, ErrPublicCacheAdminOnly) {
			t.Errorf("%s：应返回 ErrPublicCacheAdminOnly，实际 %v", dt, err)
		}
	}
}

// 私有类型不受影响：学生回传自己的数据必须继续可用。
//
// 这条是防「修得过头」的守卫——上面那条容易顺手把所有写入都拦掉。
func TestCacheSubmit_StillAcceptsPrivateDataTypes(t *testing.T) {
	_, svc, _, _ := newCacheTestServer(t, "student-1")
	ctx := context.Background()

	privateTypes := []DataType{
		DataTypeCourse, DataTypeScore, DataTypeProgress,
		DataTypeRank, DataTypePlan, DataTypePersonal,
	}
	for _, dt := range privateTypes {
		if IsPublicDataType(dt) {
			t.Fatalf("%s 不该被认定为公共类", dt)
		}
		// 用最小合法体；只关心「不被公共类规则拦下」，
		// 具体 schema 是否通过由其它测试负责。
		_, err := svc.CacheSubmit(ctx, "student-1", dt, []byte(`{"schemaVersion":1,"success":true,"payload":{}}`))
		if errors.Is(err, ErrPublicCacheAdminOnly) {
			t.Errorf("%s：私有类不该被公共类规则拦截", dt)
		}
	}
}

// 公共缓存键不含 userID：这是「必须拦住写入」的根本原因。
//
// 若哪天有人给公共类加了 userID，这条测试会失败——那时上面的拦截
// 才可以重新评估（但仍不建议放开，公共数据应由服务端代取）。
func TestCacheDataKey_PublicIsShared(t *testing.T) {
	a := cacheDataKey("student-1", DataTypeNotice)
	b := cacheDataKey("student-2", DataTypeNotice)
	if a != b {
		t.Fatalf("公共类必须共用同一个键，实际 %q vs %q", a, b)
	}
	if a != "public:notice" {
		t.Fatalf("公共键应为 public:notice，实际 %q", a)
	}

	// 私有类必须按用户隔离。
	c := cacheDataKey("student-1", DataTypeScore)
	d := cacheDataKey("student-2", DataTypeScore)
	if c == d {
		t.Fatal("私有类必须按用户隔离，不能共用键")
	}
}
