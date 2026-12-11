package store

// PGIdentityStore：身份域四类仓储（model.UserRepo / model.ProfileRepo / model.LoginMethodRepo / model.SessionStore）
// 的 **Postgres 单一实现**（原 pg_identity.go）。
//
// 为什么一个类型承担四个接口：它们操作的是同一批表、同一连接池、同一事务语义，
// 拆成四个类型只会让装配层多 new 三次、还多三份池。接口边界由 identity.go 的
// 四个窄接口保证，调用方拿到哪个接口由装配层决定，看不到本类型。
//
// 职责红线：**只做持久化，不做业务判断**。谁能不能登录、能改哪个字段，都在 identity 域。

import (
	"nongyu-backend-plus/internal/platform/model"

	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGOptions 是 Postgres 连接配置（身份仓储与测试基建共用）。
type PGOptions struct {
	// DSN 形如 postgres://user:pass@host:port/db?sslmode=disable
	DSN string
}

// PGIdentityStore 是身份域四类仓储的 Postgres 实现（model.UserRepo / model.ProfileRepo /
// model.LoginMethodRepo / model.SessionStore 都在这一类型上，装配层按接口注入）。
//
// 只做持久化，不做任何业务判断：谁能不能登录、能不能改哪个字段，都在 identity 域里决定。
type PGIdentityStore struct {
	pool *pgxpool.Pool
}

// Pool 暴露底层连接池，供诊断/批处理工具使用（业务代码不应依赖它）。
func (s *PGIdentityStore) Pool() *pgxpool.Pool { return s.pool }

// NewPGIdentityStore 构造仓储。
func NewPGIdentityStore(opts PGOptions) (*PGIdentityStore, error) {
	if opts.DSN == "" {
		return nil, fmt.Errorf("platform: PGIdentityStore 需要 DSN")
	}
	cfg, err := pgxpool.ParseConfig(opts.DSN)
	if err != nil {
		return nil, fmt.Errorf("platform: 解析 DSN 失败：%w", err)
	}
	cfg.MaxConns = 8
	cfg.ConnConfig.ConnectTimeout = 2 * time.Second // 快速失败，坏依赖不拖秒级
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	return &PGIdentityStore{pool: pool}, nil
}

// Ping 探测连通性。
func (s *PGIdentityStore) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Close 释放连接池。
func (s *PGIdentityStore) Close() error { s.pool.Close(); return nil }

// isUniqueViolation 判定唯一约束冲突（Postgres 23505）。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ── model.UserRepo ──────────────────────────────────────────────────────

// Create 实现 model.UserRepo。
func (s *PGIdentityStore) Create(ctx context.Context, studentNo string, role model.Role) (model.User, error) {
	var u model.User
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users (student_no, role) VALUES ($1, $2)
		 RETURNING id, student_no, role, status, created_at,
		           last_login_ip, last_login_device, last_login_at`,
		studentNo, int16(role),
	).Scan(&u.ID, &u.StudentNo, &u.Role, &u.Status, &u.CreatedAt, &u.LastLoginIP, &u.LastLoginDevice, &u.LastLoginAt)
	if err != nil {
		if isUniqueViolation(err) {
			return model.User{}, model.ErrAlreadyExists
		}
		return model.User{}, err
	}
	return u, nil
}

// ByStudentNo 实现 model.UserRepo。
func (s *PGIdentityStore) ByStudentNo(ctx context.Context, studentNo string) (model.User, error) {
	var u model.User
	err := s.pool.QueryRow(ctx,
		`SELECT id, student_no, role, status, created_at, last_login_ip, last_login_device, last_login_at FROM users WHERE student_no = $1`,
		studentNo,
	).Scan(&u.ID, &u.StudentNo, &u.Role, &u.Status, &u.CreatedAt, &u.LastLoginIP, &u.LastLoginDevice, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.User{}, model.ErrNotFound
	}
	if err != nil {
		return model.User{}, err
	}
	return u, nil
}

// ByID 实现 model.UserRepo。
func (s *PGIdentityStore) ByID(ctx context.Context, id int64) (model.User, error) {
	var u model.User
	err := s.pool.QueryRow(ctx,
		`SELECT id, student_no, role, status, created_at, last_login_ip, last_login_device, last_login_at FROM users WHERE id = $1`, id,
	).Scan(&u.ID, &u.StudentNo, &u.Role, &u.Status, &u.CreatedAt, &u.LastLoginIP, &u.LastLoginDevice, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.User{}, model.ErrNotFound
	}
	if err != nil {
		return model.User{}, err
	}
	return u, nil
}

// SetStatus 实现 model.UserRepo。
func (s *PGIdentityStore) SetStatus(ctx context.Context, id int64, status model.UserStatus) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE users SET status = $2, updated_at = now() WHERE id = $1`, id, int16(status))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return model.ErrNotFound
	}
	return nil
}

// TouchLogin 记录一次成功登录的审计三元组（issue #29）。
//
// 只在登录成功路径调用一次；不要挂到每个请求上（写放大会压垮 users 表）。
// ip/device 允许为空（取不到客户端信息时不阻塞登录）。
func (s *PGIdentityStore) TouchLogin(ctx context.Context, id int64, ip, device string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE users
		    SET last_login_ip = $2, last_login_device = $3, last_login_at = now(), updated_at = now()
		  WHERE id = $1`, id, strings.TrimSpace(ip), strings.TrimSpace(device))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return model.ErrNotFound
	}
	return nil
}

// SetRole 改用户角色（管理台用，不在 model.UserRepo 接口里，避免业务域随手改权限）。
func (s *PGIdentityStore) SetRole(ctx context.Context, id int64, role model.Role) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE users SET role = $2, updated_at = now() WHERE id = $1`, id, int16(role))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return model.ErrNotFound
	}
	return nil
}

// ── model.UserAdminRepo ─────────────────────────────────────────────────

// ListUsers 实现 model.UserAdminRepo：管理端用户列表。
//
// 用 id 游标而非 OFFSET：用户表只增不减，深分页时 OFFSET 要扫掉前面所有行，
// 而 id > $after 走主键索引是直达的，也不会因为并发插入而漏记录。
//
// 左连 user_profiles 取姓名：画像可能还没建（用户刚注册没同步过学校档案），
// 用 LEFT JOIN 而不是 INNER JOIN——否则「没有画像的用户」会在列表里凭空消失，
// 而那恰恰是管理员最需要看到的一批（刚注册、还没补全信息）。
func (s *PGIdentityStore) ListUsers(ctx context.Context, f model.UserListFilter) ([]model.UserListItem, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	// 动态拼条件：每个条件都对应一个显式参数，绝不把用户输入拼进 SQL。
	var (
		where = []string{"u.id > $1"}
		args  = []any{f.AfterID}
	)
	add := func(clause string, val any) {
		args = append(args, val)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		add("u.student_no ILIKE $%d", "%"+kw+"%")
	}
	if f.Role != nil {
		add("u.role = $%d", int16(*f.Role))
	}
	if f.Status != nil {
		add("u.status = $%d", int16(*f.Status))
	}
	args = append(args, limit)

	query := fmt.Sprintf(`
		SELECT u.id, u.student_no, u.role, u.status, u.created_at,
		       COALESCE(p.name, ''), COALESCE(p.college, ''),
		       COALESCE(p.major, ''), COALESCE(p.class_name, ''), COALESCE(p.grade, '')
		  FROM users u
		  LEFT JOIN user_profiles p ON p.user_id = u.id
		 WHERE %s
		 ORDER BY u.id ASC
		 LIMIT $%d`, strings.Join(where, " AND "), len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.UserListItem, 0, limit)
	for rows.Next() {
		var it model.UserListItem
		var role, status int16
		if err := rows.Scan(&it.ID, &it.StudentNo, &role, &status, &it.CreatedAt,
			&it.Name, &it.College, &it.Major, &it.ClassName, &it.Grade); err != nil {
			return nil, err
		}
		it.Role = model.Role(role)
		it.Status = model.UserStatus(status)
		out = append(out, it)
	}
	return out, rows.Err()
}

// ── model.ProfileRepo ───────────────────────────────────────────────────

// Upsert 实现 model.ProfileRepo（整体写入；字段分权由业务域保证）。
func (s *PGIdentityStore) Upsert(ctx context.Context, p model.Profile) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_profiles
			(user_id, name, id_card_sealed, id_card_suffix4, college, major, class_name, grade,
			 qq, avatar_url, exam_no, gender, study_duration, education_level, new_major,
			 new_class_name, enrollment_status, enrollment_date, nation, political_status,
			 home_address, train_station, personal_phone, home_phone, specialty,
			 nickname, email, birthday, avatar_source_url,
			 cover_url, badge, public_tags, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,
		        $9,$10,$11,$12,$13,$14,$15,
		        $16,$17,$18,$19,$20,
		        $21,$22,$23,$24,$25,
		        $26,$27,$28,$29,
		        $30,$31,$32, now())
		ON CONFLICT (user_id) DO UPDATE SET
			name = EXCLUDED.name,
			id_card_sealed = EXCLUDED.id_card_sealed,
			id_card_suffix4 = EXCLUDED.id_card_suffix4,
			college = EXCLUDED.college,
			major = EXCLUDED.major,
			class_name = EXCLUDED.class_name,
			grade = EXCLUDED.grade,
			qq = EXCLUDED.qq,
			avatar_url = EXCLUDED.avatar_url,
			exam_no = EXCLUDED.exam_no,
			gender = EXCLUDED.gender,
			study_duration = EXCLUDED.study_duration,
			education_level = EXCLUDED.education_level,
			new_major = EXCLUDED.new_major,
			new_class_name = EXCLUDED.new_class_name,
			enrollment_status = EXCLUDED.enrollment_status,
			enrollment_date = EXCLUDED.enrollment_date,
			nation = EXCLUDED.nation,
			political_status = EXCLUDED.political_status,
			home_address = EXCLUDED.home_address,
			train_station = EXCLUDED.train_station,
			personal_phone = EXCLUDED.personal_phone,
			home_phone = EXCLUDED.home_phone,
			specialty = EXCLUDED.specialty,
			nickname = EXCLUDED.nickname,
			email = EXCLUDED.email,
			birthday = EXCLUDED.birthday,
			avatar_source_url = EXCLUDED.avatar_source_url,
			cover_url = EXCLUDED.cover_url,
			badge = EXCLUDED.badge,
			public_tags = EXCLUDED.public_tags,
			updated_at = now()`,
		p.UserID, p.Name, p.IDCardSealed, p.IDCardSuffix4,
		p.College, p.Major, p.ClassName, p.Grade,
		p.QQ, p.AvatarURL, p.ExamNo, p.Gender, p.StudyDuration, p.EducationLevel, p.NewMajor,
		p.NewClassName, p.EnrollmentStatus, p.EnrollmentDate, p.Nation, p.PoliticalStatus,
		p.HomeAddress, p.TrainStation, p.PersonalPhone, p.HomePhone, p.Specialty,
		p.Nickname, p.Email, p.Birthday, p.AvatarSourceURL,
		p.CoverURL, p.Badge, nonNilTags(p.PublicTags))
	return err
}

// ByUserID 实现 model.ProfileRepo。
func (s *PGIdentityStore) ByUserID(ctx context.Context, userID int64) (model.Profile, error) {
	var p model.Profile
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, name, id_card_sealed, id_card_suffix4, college, major, class_name, grade,
		       qq, avatar_url, exam_no, gender, study_duration, education_level, new_major,
		       new_class_name, enrollment_status, enrollment_date, nation, political_status,
		       home_address, train_station, personal_phone, home_phone, specialty,
		       nickname, email, birthday, avatar_source_url,
		       cover_url, badge, public_tags, updated_at
		  FROM user_profiles WHERE user_id = $1`, userID,
	).Scan(&p.UserID, &p.Name, &p.IDCardSealed, &p.IDCardSuffix4,
		&p.College, &p.Major, &p.ClassName, &p.Grade,
		&p.QQ, &p.AvatarURL, &p.ExamNo, &p.Gender, &p.StudyDuration, &p.EducationLevel, &p.NewMajor,
		&p.NewClassName, &p.EnrollmentStatus, &p.EnrollmentDate, &p.Nation, &p.PoliticalStatus,
		&p.HomeAddress, &p.TrainStation, &p.PersonalPhone, &p.HomePhone, &p.Specialty,
		&p.Nickname, &p.Email, &p.Birthday, &p.AvatarSourceURL,
		&p.CoverURL, &p.Badge, &p.PublicTags, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Profile{}, model.ErrNotFound
	}
	if err != nil {
		return model.Profile{}, err
	}
	return p, nil
}

// ── model.LoginMethodRepo ───────────────────────────────────────────────

// Bind 实现 model.LoginMethodRepo。
func (s *PGIdentityStore) Bind(ctx context.Context, m model.LoginMethod) (model.LoginMethod, error) {
	var out model.LoginMethod
	var kind string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO login_methods (user_id, kind, identifier, secret_ref)
		VALUES ($1, $2, $3, $4)
		RETURNING id, user_id, kind, identifier, secret_ref, bound_at`,
		m.UserID, string(m.Kind), m.Identifier, m.SecretSealed,
	).Scan(&out.ID, &out.UserID, &kind, &out.Identifier, &out.SecretSealed, &out.BoundAt)
	if err != nil {
		if isUniqueViolation(err) {
			return model.LoginMethod{}, model.ErrAlreadyExists
		}
		return model.LoginMethod{}, err
	}
	out.Kind = model.LoginMethodKind(kind)
	return out, nil
}

// ByIdentifier 实现 model.LoginMethodRepo。
func (s *PGIdentityStore) ByIdentifier(ctx context.Context, kind model.LoginMethodKind, identifier string) (model.LoginMethod, error) {
	var m model.LoginMethod
	var k string
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, kind, identifier, secret_ref, bound_at
		  FROM login_methods WHERE kind = $1 AND identifier = $2`, string(kind), identifier,
	).Scan(&m.ID, &m.UserID, &k, &m.Identifier, &m.SecretSealed, &m.BoundAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.LoginMethod{}, model.ErrNotFound
	}
	if err != nil {
		return model.LoginMethod{}, err
	}
	m.Kind = model.LoginMethodKind(k)
	return m, nil
}

// ByUserAndKind 实现 model.LoginMethodRepo。
func (s *PGIdentityStore) ByUserAndKind(ctx context.Context, userID int64, kind model.LoginMethodKind) (model.LoginMethod, error) {
	var m model.LoginMethod
	var k string
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, kind, identifier, secret_ref, bound_at
		  FROM login_methods WHERE user_id = $1 AND kind = $2`, userID, string(kind),
	).Scan(&m.ID, &m.UserID, &k, &m.Identifier, &m.SecretSealed, &m.BoundAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.LoginMethod{}, model.ErrNotFound
	}
	if err != nil {
		return model.LoginMethod{}, err
	}
	m.Kind = model.LoginMethodKind(k)
	return m, nil
}

// UpdateSecret 实现 model.LoginMethodRepo。
func (s *PGIdentityStore) UpdateSecret(ctx context.Context, userID int64, kind model.LoginMethodKind, sealed []byte) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE login_methods SET secret_ref = $3 WHERE user_id = $1 AND kind = $2`,
		userID, string(kind), sealed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return model.ErrNotFound
	}
	return nil
}

// Unbind 实现 model.LoginMethodRepo。
func (s *PGIdentityStore) Unbind(ctx context.Context, userID int64, kind model.LoginMethodKind) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM login_methods WHERE user_id = $1 AND kind = $2`, userID, string(kind))
	return err
}

// ── model.SessionStore ──────────────────────────────────────────────────

// CreateSession 实现 model.SessionStore。
func (s *PGIdentityStore) CreateSession(ctx context.Context, sess model.Session) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sessions (id, user_id, scope, device_id, expires_at, created_at)
		VALUES ($1,$2,$3,$4,$5, now())`,
		sess.ID, sess.UserID, string(sess.Scope), sess.DeviceID, sess.ExpiresAt)
	return err
}

// SessionByID 实现 model.SessionStore。
func (s *PGIdentityStore) SessionByID(ctx context.Context, id string) (model.Session, error) {
	var sess model.Session
	var scope string
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, scope, device_id, expires_at, revoked_at, created_at
		  FROM sessions WHERE id = $1`, id,
	).Scan(&sess.ID, &sess.UserID, &scope, &sess.DeviceID,
		&sess.ExpiresAt, &sess.RevokedAt, &sess.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Session{}, model.ErrNotFound
	}
	if err != nil {
		return model.Session{}, err
	}
	sess.Scope = model.SessionScope(scope)
	return sess, nil
}

// Revoke 实现 model.SessionStore（幂等：已吊销或不存在都不报错）。
func (s *PGIdentityStore) Revoke(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sessions SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	return err
}

// RevokeByUserScope 吊销该用户在该 scope 下所有未吊销会话，返回受影响条数。
// 「App 单设备登录顶替」与「管理台强制下线」都走这里。
func (s *PGIdentityStore) RevokeByUserScope(ctx context.Context, userID int64, scope model.SessionScope) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE sessions SET revoked_at = now()
		 WHERE user_id = $1 AND scope = $2 AND revoked_at IS NULL`,
		userID, string(scope))
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// ListSessions 实现 model.SessionStore：只返回未吊销且未过期的会话。
//
// 过期判定用调用方传入的 now 而不是 SQL 的 now()：测试要能用固定时钟，
// 而「现在几点」在本仓一律由注入的 Clock 决定（与 session.Active 同口径）。
func (s *PGIdentityStore) ListSessions(ctx context.Context, userID int64, scope model.SessionScope, now time.Time) ([]model.Session, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, scope, device_id, expires_at, revoked_at, created_at
		  FROM sessions
		 WHERE user_id = $1 AND scope = $2 AND revoked_at IS NULL AND expires_at > $3
		 ORDER BY created_at DESC, id DESC`,
		userID, string(scope), now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.Session, 0, 4)
	for rows.Next() {
		var sess model.Session
		var sc string
		if err := rows.Scan(&sess.ID, &sess.UserID, &sc, &sess.DeviceID,
			&sess.ExpiresAt, &sess.RevokedAt, &sess.CreatedAt); err != nil {
			return nil, err
		}
		sess.Scope = model.SessionScope(sc)
		out = append(out, sess)
	}
	return out, rows.Err()
}

// RevokeOthers 实现 model.SessionStore：吊销除 keepID 外的全部有效会话。
// 「踢掉其他设备」必须走这一条而不是 RevokeByUserScope：App 是单设备语义，
// 当前这条会话本身就是设备之一，用 RevokeByUserScope 会把用户自己一起踢下去，
// 表现为「点了一下踢下线，结果自己也退出登录了」。
func (s *PGIdentityStore) RevokeOthers(ctx context.Context, userID int64, scope model.SessionScope, keepID string) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE sessions SET revoked_at = now()
		 WHERE user_id = $1 AND scope = $2 AND revoked_at IS NULL
		   AND ($3 = '' OR id <> $3)`,
		userID, string(scope), keepID)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// nonNilTags 保证写库时拿到的是空切片而不是 nil。
//
// 为什么需要：nil 的 []string 会被 pgx 编码成 SQL NULL，而
// user_profiles.public_tags 是 NOT NULL DEFAULT '{}'——直接写 nil
// 会撞约束报错。空切片则编码成 '{}'，语义也正确（「没有标签」）。
func nonNilTags(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

// RevokeOne 实现 model.SessionStore：按 (userID, scope, sessionID) 吊销一条。
//
// 返回 0 同时覆盖两种情况：「这条会话不属于该用户」与「已经失效」。
// 对调用方来说两者是同一个事实——没有可踢的东西，不必区分也**不应该**区分：
// 区分会让「猜别人的会话 id」变成一种可探测的接口。
func (s *PGIdentityStore) RevokeOne(ctx context.Context, userID int64, scope model.SessionScope, sessionID string) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE sessions SET revoked_at = now()
		 WHERE id = $1 AND user_id = $2 AND scope = $3 AND revoked_at IS NULL`,
		sessionID, userID, string(scope))
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}
