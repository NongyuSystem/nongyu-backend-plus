package bridge

// 学工完整档案的读取桥（装配层）。
//
// 职责：把 identity store 的 GetStudentProfile 翻译成
// identityuser.StudentProfileView，让 user 子域不必 import store。
//
// 这里同时负责**身份证解密**：store 层不持密钥（它只存密文），
// 而接口要的是明文号。把解密放在桥里而不是 store 里，是刻意的——
// 密钥只出现在装配层由 .env 派生的那一个地方，持久化层永远只碰密文。

import (
	"context"

	identitystore "nongyu-backend-plus/internal/identity/store"
	identityuser "nongyu-backend-plus/internal/identity/user"
	"nongyu-backend-plus/internal/platform"
)

// StudentProfile 把 PGIdentityStore 的读取方法接成 user 侧接口。
type StudentProfile struct {
	store *identitystore.PGIdentityStore
	// idCardBox 解密学籍档案里的身份证密文；nil 表示未配置，
	// 此时明文号留空并由 idCardUnavailable 说明原因。
	idCardBox platform.Cipher
}

// NewStudentProfile 构造读取桥。store 为 nil 时返回的桥每次都说「没有档案」，
// 让装配层可以无条件注入（本地内存模式下也能起服务）。
func NewStudentProfile(store *identitystore.PGIdentityStore, idCardBox platform.Cipher) StudentProfile {
	return StudentProfile{store: store, idCardBox: idCardBox}
}

// FullStudentProfile 实现 identityuser.StudentProfileReader。
//
// 返回 (view, missing, err)：missing=true 表示该用户还没同步过学工档案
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
	return b.toView(p), false, nil
}

// toView 把内部结构翻成接口视图（小写 tag，密文不出现）。
func (b StudentProfile) toView(p *identitystore.StudentProfile) identityuser.StudentProfileView {
	v := identityuser.StudentProfileView{
		StudentNo: p.StudentNo,

		OneCardNo: p.OneCardNo, StudentName: p.StudentName,
		Sex: p.Sex, SexName: p.SexName,
		Nationality: p.Nationality, NationalityName: p.NationalityName,
		IDCardSuffix4: p.IDCardSuffix4,
		Birthday:      p.Birthday, Photo: p.Photo, Age: p.Age,

		CollegeNo: p.CollegeNo, CollegeName: p.CollegeName,
		SpecialtyNo: p.SpecialtyNo, SpecialtyName: p.SpecialtyName,
		Grade: p.Grade, ClassNo: p.ClassNo, ClassName: p.ClassName,
		CampusName: p.CampusName, DormAddress: p.DormAddress,
		StudyYears: p.StudyYears, InSchoolDate: p.InSchoolDate,
		StudentStateName: p.StudentStateName, CurrentStateName: p.CurrentStateName,

		ExamineeNo: p.ExamineeNo, HighSchool: p.HighSchool,
		SourceLocation: p.SourceLocation,

		Email: p.Email, MobilePhone: p.MobilePhone, Wechat: p.Wechat, QQ: p.QQ,

		EmergencyContact: p.EmergencyContact, EmergencyRelationship: p.EmergencyRelationship,
		EmergencyTelephone: p.EmergencyTelephone, EmergencyAddress: p.EmergencyAddress,

		FamilyAddress: p.FamilyAddress, FamilyDetailAddress: p.FamilyDetailAddress,
		FamilyTelephone: p.FamilyTelephone, FamilyPostalNo: p.FamilyPostalNo,

		NamePinyin: p.NamePinyin, BloodTypeName: p.BloodTypeName,
		Height: p.Height, Weight: p.Weight, NativePlace: p.NativePlace,

		Nickname: p.Nickname, AvatarURL: p.AvatarURL,
	}
	if !p.SyncedAt.IsZero() {
		v.SyncedAt = p.SyncedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	if !p.UpdatedAt.IsZero() {
		v.UpdatedAt = p.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}

	// 解密身份证：失败不静默，用 unavailable 说明原因——
	// 否则会被误读成「这个人没录身份证」。
	switch {
	case len(p.IDCardSealed) == 0:
		v.IDCardUnavailable = "该用户未录入身份证号"
	case b.idCardBox == nil:
		v.IDCardUnavailable = "服务未配置身份证解密密钥"
	default:
		plain, derr := b.idCardBox.Open(p.IDCardSealed)
		if derr != nil {
			// 错误文本不外泄（可能含密钥相关信息）。
			v.IDCardUnavailable = "身份证解密失败"
		} else {
			v.IDCard = string(plain)
		}
	}
	return v
}
