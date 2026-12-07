package store

// 学工完整档案的**读取**（管理端「查看完整用户信息」用）。
//
// 特有的取舍：读取只覆盖主表的正规列，13 个分组的 jsonb 原文**不在本方法返回**。
// 理由：分组原文是「一字段都不丢」的兜底存储（上游随时加字段），
// 管理端要展示的是**已解释清楚的字段**；把原始 jsonb 直接抛给前端，
// 等于把「哪个字段是什么意思」这个解释责任推给客户端。
// 真要排查看原文，单独查 student_profile_groups 即可。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// StudentProfile 是学工完整档案（主表列）。
//
// ⚠️ 这是**内部结构**，不是接口响应。字段全部无 json tag 意味着
// encoding/json 会输出大写键名，而 IDCardSealed 是 []byte 会被编成
// base64 整段下发——这两条都属于「直接 c.JSON 它就出事」。
// 接口响应一律用 identityuser.StudentProfileView（小写 tag、密文不出现），
// 本结构上的 json:"-" 只是兜底，防止将来有人顺手把它塞进响应。
type StudentProfile struct {
	StudentNo string

	OneCardNo       string // 一卡通号
	StudentName     string
	Sex             string
	SexName         string
	Nationality     string // 民族代码
	NationalityName string // 民族名称
	// IDCardSealed 是密文；解密由调用方负责（platform 层不持密钥）。
	// json:"-" 是硬约束：密文绝不能出现在任何 HTTP 响应里。
	IDCardSealed  []byte `json:"-"`
	IDCardSuffix4 string
	Birthday      string
	Photo         string
	Age           int

	CollegeNo        string
	CollegeName      string
	SpecialtyNo      string
	SpecialtyName    string
	Grade            string
	ClassNo          string
	ClassName        string
	CampusName       string
	DormAddress      string
	StudyYears       string
	InSchoolDate     string
	StudentStateName string
	CurrentStateName string

	ExamineeNo     string
	HighSchool     string
	SourceLocation string

	Email       string
	MobilePhone string
	Wechat      string
	QQ          string

	EmergencyContact      string
	EmergencyRelationship string
	EmergencyTelephone    string
	EmergencyAddress      string

	FamilyAddress       string
	FamilyDetailAddress string
	FamilyTelephone     string
	FamilyPostalNo      string

	NamePinyin    string
	BloodTypeName string
	Height        string
	Weight        string
	NativePlace   string

	Nickname  string
	AvatarURL string

	SyncedAt  time.Time
	UpdatedAt time.Time
}

// GetStudentProfile 按学号读完整学籍档案；不存在返回 (nil, nil)。
//
// 返回 (nil, nil) 而不是 ErrNotFound：管理端查一个「还没同步过学工档案」的用户
// 是正常态（例如刚注册），前端应展示「暂无学籍档案」而不是报错。
func (s *PGIdentityStore) GetStudentProfile(ctx context.Context, studentNo string) (*StudentProfile, error) {
	if studentNo == "" {
		return nil, nil
	}
	var p StudentProfile
	var syncedAt, updatedAt sql.NullTime
	err := s.pool.QueryRow(ctx, `
		SELECT student_no, one_card_no, student_name, sex, sex_name,
		       nationality, nationality_name, id_card_sealed, id_card_suffix4,
		       birthday, photo, age,
		       college_no, college_name, specialty_no, specialty_name,
		       grade, class_no, class_name, campus_name, dorm_address,
		       study_years, in_school_date, student_state_name, current_state_name,
		       examinee_no, high_school, source_location,
		       email, mobile_phone, wechat, qq,
		       emergency_contact, emergency_relationship, emergency_telephone, emergency_address,
		       family_address, family_detail_address, family_telephone, family_postal_no,
		       name_pinyin, blood_type_name, height, weight, native_place,
		       nickname, avatar_url, synced_at, updated_at
		  FROM student_profiles WHERE student_no = $1`, studentNo,
	).Scan(
		&p.StudentNo, &p.OneCardNo, &p.StudentName, &p.Sex, &p.SexName,
		&p.Nationality, &p.NationalityName, &p.IDCardSealed, &p.IDCardSuffix4,
		&p.Birthday, &p.Photo, &p.Age,
		&p.CollegeNo, &p.CollegeName, &p.SpecialtyNo, &p.SpecialtyName,
		&p.Grade, &p.ClassNo, &p.ClassName, &p.CampusName, &p.DormAddress,
		&p.StudyYears, &p.InSchoolDate, &p.StudentStateName, &p.CurrentStateName,
		&p.ExamineeNo, &p.HighSchool, &p.SourceLocation,
		&p.Email, &p.MobilePhone, &p.Wechat, &p.QQ,
		&p.EmergencyContact, &p.EmergencyRelationship, &p.EmergencyTelephone, &p.EmergencyAddress,
		&p.FamilyAddress, &p.FamilyDetailAddress, &p.FamilyTelephone, &p.FamilyPostalNo,
		&p.NamePinyin, &p.BloodTypeName, &p.Height, &p.Weight, &p.NativePlace,
		&p.Nickname, &p.AvatarURL, &syncedAt, &updatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("platform: 读取学工档案失败：%w", err)
	}
	if syncedAt.Valid {
		p.SyncedAt = syncedAt.Time
	}
	if updatedAt.Valid {
		p.UpdatedAt = updatedAt.Time
	}
	return &p, nil
}
