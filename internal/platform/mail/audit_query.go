package mail

// 审计流水的**查询**能力（管理端运维用）。
//
// 与写入路径的关系：写入在 PGAuditStore 里异步批量完成，查询走同一个连接池、
// 但**不经过缓冲**——看到的是已落库的部分。这是刻意的不对称：
// 查询后立刻看到「最近 1 秒内刚发生的事」并不重要，重要的是查询绝不能
// 因为等待写缓冲而阻塞或误报。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AuditQuery 是审计查询的筛选条件。零值表示不筛。
type AuditQuery struct {
	// UserID 精确匹配。空串表示不筛。
	UserID string
	// Action 精确匹配（login / fetch / webvpn_ticket / cache_miss ...）。
	Action string
	// Result 精确匹配（ok / target_denied / ...）。
	Result string
	// Since / Until 是时间范围（含边界）。零值表示不限。
	Since time.Time
	Until time.Time
	// AfterID 是游标：只返回 id < AfterID 的记录（按 id 倒序翻页）。
	//
	// 审计是「看最近的」，所以游标向**旧**方向走：首次请求传 0 取最新一页，
	// 之后把本页最小的 id 传回来继续往旧翻。
	AfterID int64
	// Limit 是本页最大条数（调用方夹到合理区间）。
	Limit int
}

// AuditRecord 是查询结果的一行（比 AuditEntry 多 id，便于游标翻页）。
type AuditRecord struct {
	ID int64
	AuditEntry
}

// QueryAudit 按条件分页查询审计流水，按 id 倒序（最新在前）。
//
// 只读、参数化：所有筛选条件都走占位符，绝不把用户输入拼进 SQL。
func QueryAudit(ctx context.Context, pool *pgxpool.Pool, q AuditQuery) ([]AuditRecord, error) {
	if pool == nil {
		return nil, fmt.Errorf("audit: 未配置数据库连接池")
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	var (
		where = []string{"1=1"}
		args  []any
	)
	add := func(clause string, val any) {
		args = append(args, val)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	if q.UserID != "" {
		add("user_id = $%d", q.UserID)
	}
	if q.Action != "" {
		add("action = $%d", q.Action)
	}
	if q.Result != "" {
		add("result = $%d", q.Result)
	}
	if !q.Since.IsZero() {
		add("occurred_at >= $%d", q.Since)
	}
	if !q.Until.IsZero() {
		add("occurred_at <= $%d", q.Until)
	}
	if q.AfterID > 0 {
		add("id < $%d", q.AfterID)
	}
	args = append(args, limit)

	sql := fmt.Sprintf(`
		SELECT id, request_id, user_id, action, target, result, occurred_at
		  FROM audit_log
		 WHERE %s
		 ORDER BY id DESC
		 LIMIT $%d`, strings.Join(where, " AND "), len(args))

	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("audit: 查询失败：%w", err)
	}
	defer rows.Close()

	out := make([]AuditRecord, 0, limit)
	for rows.Next() {
		var r AuditRecord
		if err := rows.Scan(&r.ID, &r.RequestID, &r.UserID, &r.Action,
			&r.Target, &r.Result, &r.OccurredAt); err != nil {
			return nil, fmt.Errorf("audit: 扫描失败：%w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QueryAuditStats 返回审计的**汇总计数**（按 action + result 分组）。
//
// 运维最常见的两个问题：「最近什么动作在失败」「哪个动作量最大」，
// 直接给分组计数比让人翻几千行明细有用。
func QueryAuditStats(ctx context.Context, pool *pgxpool.Pool, since time.Time) ([]AuditStat, error) {
	if pool == nil {
		return nil, fmt.Errorf("audit: 未配置数据库连接池")
	}
	if since.IsZero() {
		since = time.Now().Add(-24 * time.Hour)
	}
	rows, err := pool.Query(ctx, `
		SELECT action, result, count(*) AS n
		  FROM audit_log
		 WHERE occurred_at >= $1
		 GROUP BY action, result
		 ORDER BY n DESC`, since)
	if err != nil {
		return nil, fmt.Errorf("audit: 统计失败：%w", err)
	}
	defer rows.Close()

	out := make([]AuditStat, 0, 16)
	for rows.Next() {
		var s AuditStat
		if err := rows.Scan(&s.Action, &s.Result, &s.Count); err != nil {
			return nil, fmt.Errorf("audit: 统计扫描失败：%w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AuditStat 是一行分组统计。
type AuditStat struct {
	Action string `json:"action"`
	Result string `json:"result"`
	Count  int64  `json:"count"`
}
