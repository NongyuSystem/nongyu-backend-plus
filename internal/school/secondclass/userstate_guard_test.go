package secondclass

import (
	"bytes"
	"context"
	"net/http"
	"sort"
	"strings"
	"testing"
)

// userStateFields 是「**随当前登录者**变化」的字段名——判据是「我看到的值和别人
// 看到的不一样」，不是「含用户相关数据」。
//
// 两类的区别很关键：
//   - collectFlag / signInTime / canJoin：**我**有没有收藏、**我**几点签的到、
//     **我**能不能报名 —— 甲和乙看同一个活动会得到不同的值，不能共享。
//   - userStatus / uid / realName：描述的是**作为数据主体出现的另一个人**
//     （活动成员名单里的那位同学的状态）。同一份名单给甲乙看完全一样，可以共享。
//
// 弄混这两者会让守卫把所有含"用户"字样的接口都判成私有，等于退回改动前。
var userStateFields = []string{
	// 收藏 / 签到 —— 描述浏览者自己
	"collectFlag", "signFlag", "signInTime", "signBackTime",
	"signUpTime", "signOutTime", "lastSignInTime", "lastSignBackTime",
	// 身份 / 权限 —— 描述浏览者自己
	"currentUserButton", "currentUserIdentity",
	// 参与 / 评价 —— 描述浏览者自己
	"canJoin", "evaluationScore", "triviaStatus",
	// 已读 —— 描述浏览者自己
	"bulletinReadFlag", "readFlag",
}

// TestSharedFlagMatchesSchemaUserState 是本方案的核心守卫。
//
// 保护的是这样一条链：schema 里出现用户态字段 → 该 dataType 必须 shared=false →
// 否则全校共享一份缓存，甲的收藏/签到状态会显示给乙。
//
// 判定依据是 embedded 的 schema/*.json（真正的回传形状），不是 VO 猜测：
// schema 允许出现的字段，才可能真的被写进缓存。
func TestSharedFlagMatchesSchemaUserState(t *testing.T) {
	// 反向索引：dataType → 它的 schema 里出现了哪些用户态字段
	offenders := map[DataType][]string{}

	for _, dt := range KnownDataTypes() {
		raw, err := schemaFS.ReadFile("schema/" + string(dt) + ".json")
		if err != nil {
			t.Fatalf("%q 读不到 schema: %v", dt, err)
		}
		// schema 是 JSON 文本，直接按字段名扫比解析更稳：
		// 字段名前必然带引号并紧跟冒号，能避开描述文案里的同名词。
		hits := []string{}
		for _, f := range userStateFields {
			if bytes.Contains(raw, []byte(`"`+f+`":`)) {
				hits = append(hits, f)
			}
		}
		if len(hits) > 0 && dt.IsShared() {
			offenders[dt] = hits
		}
	}

	if len(offenders) > 0 {
		keys := make([]DataType, 0, len(offenders))
		for dt := range offenders {
			keys = append(keys, dt)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for _, k := range keys {
			t.Errorf("dataType %q 的 schema 含用户态字段 %v，但它被标成 shared=true —— "+
				"全校共享一份缓存会把某个人的状态显示给别人。请把 dataTypeSpecs 里这条改成 shared: false",
				k, offenders[k])
		}
	}
}

// TestSharedFlagCoverage 确认分档不是一边倒：既有共享的也有隔离的。
//
// 防止两种退化：全标 false（等于没改，N 份重复 JSON）或全标 true（必定串数据）。
func TestSharedFlagCoverage(t *testing.T) {
	var shared, private int
	for _, dt := range KnownDataTypes() {
		if dt.IsShared() {
			shared++
		} else {
			private++
		}
	}
	if shared == 0 {
		t.Error("没有任何 shared dataType——改动退化成「全部按用户隔离」，白占 N 倍存储")
	}
	if private == 0 {
		t.Errorf("没有任何 private dataType——全部共享，用户态数据必然串")
	}
	t.Logf("共享 %d 个 / 按用户隔离 %d 个（共 %d）", shared, private, shared+private)
}

// TestPublicCacheKeyIgnoresUser 验证共享类的键与用户无关、私有类的键与用户有关。
func TestPublicCacheKeyIgnoresUser(t *testing.T) {
	var sharedDT, privateDT DataType
	for _, dt := range KnownDataTypes() {
		if dt.IsShared() && sharedDT == "" {
			sharedDT = dt
		}
		if !dt.IsShared() && privateDT == "" {
			privateDT = dt
		}
	}
	if sharedDT == "" || privateDT == "" {
		t.Fatal("词表里应同时存在共享类与私有类")
	}

	a := cacheDataKey("user-A", sharedDT)
	b := cacheDataKey("user-B", sharedDT)
	if a != b {
		t.Errorf("共享类 %q 的键应与人无关，实际 %q vs %q", sharedDT, a, b)
	}
	if !strings.HasPrefix(a, "public:") {
		t.Errorf("共享类键应以保留字 public: 开头，实际 %q", a)
	}

	pa := cacheDataKey("user-A", privateDT)
	pb := cacheDataKey("user-B", privateDT)
	if pa == pb {
		t.Errorf("私有类 %q 的键必须按用户区分，实际都是 %q", privateDT, pa)
	}
}

// TestPublicCacheKeyShape 确认两类键的形状不会互相误伤。
//
// 共享键是 "public:<dt>"，私有键是 "<userID>:<dt>"。两者形状相同，靠 dataType 段
// 区分不了——真正的隔离保证来自「同一 (userID, dt) 只会走其中一条分支」。
// 这里只钉住这一点：同一个 dt 在 shared 标记下键稳定性可预测，且两类不会同时产生。
// （用户 ID 是农屿内部生成的，不会等于保留字 public，故不做同形碰撞模拟。）
func TestPublicCacheKeyShape(t *testing.T) {
	for _, dt := range KnownDataTypes() {
		sharedKey := cacheDataKey("user-A", dt)
		if dt.IsShared() {
			if !strings.HasPrefix(sharedKey, "public:") {
				t.Errorf("共享类 %q 的键应以 public: 开头，实际 %q", dt, sharedKey)
			}
			if sharedKey != cacheDataKey("user-B", dt) {
				t.Errorf("共享类 %q 的键必须与人无关", dt)
			}
		} else {
			if strings.HasPrefix(sharedKey, "public:") {
				t.Errorf("私有类 %q 的键不应落在 public 命名空间，实际 %q", dt, sharedKey)
			}
			if sharedKey == cacheDataKey("user-B", dt) {
				t.Errorf("私有类 %q 的键必须按用户区分", dt)
			}
		}
	}
}

// TestPublicInvalidateRejected 公共类缓存不允许普通端点失效（否则任一学生清空全校缓存）。
func TestPublicInvalidateRejected(t *testing.T) {
	_, svc, _, _ := newCacheTestServer(t, "u-1")

	var sharedDT DataType
	for _, dt := range KnownDataTypes() {
		if dt.IsShared() {
			sharedDT = dt
			break
		}
	}
	if sharedDT == "" {
		t.Fatal("词表里应存在共享类")
	}

	if err := svc.CacheInvalidate(context.Background(), "u-1", sharedDT); err == nil {
		t.Fatalf("公共类 %q 的失效应被拒绝", sharedDT)
	} else if err != ErrPublicCacheReadOnly {
		t.Fatalf("应回 ErrPublicCacheReadOnly，实际 %v", err)
	}
}

// TestPublicInvalidateHTTPForbidden 走 HTTP 层确认状态码与错误码（外部可观察行为）。
//
// 允许普通 DELETE 打公共类的后果是「任一学生清空全校缓存」，所以这条必须是 403 而非 429/200。
func TestPublicInvalidateHTTPForbidden(t *testing.T) {
	engine, _, _, _ := newCacheTestServer(t, "u-1")

	res := doJSON(t, engine, http.MethodDelete, cachePath+"actTypeDict", "")
	if res.status != http.StatusForbidden {
		t.Fatalf("公共类 DELETE 应回 403，实际 %d: %s", res.status, res.raw)
	}
	if res.body["code"] != "public_cache_read_only" {
		t.Errorf("code 应为 public_cache_read_only，实际 %v", res.body["code"])
	}
}

// TestPrivateInvalidateStillWorks 确保分档没有误伤私有类：私有类 DELETE 行为不变。
func TestPrivateInvalidateStillWorks(t *testing.T) {
	engine, _, _, _ := newCacheTestServer(t, "u-1")

	res := doJSON(t, engine, http.MethodDelete, cachePath+"ranking", "")
	if res.status != http.StatusOK || res.body["invalidated"] != true {
		t.Fatalf("私有类 DELETE 应成功，实际 %d: %s", res.status, res.raw)
	}
}

// TestSchemaFilesAreEmbedded 确认守卫读的是真正打包进二进制的 schema，
// 而不是磁盘上后来被改动的文件——否则守卫可能对着过时内容判定。
func TestSchemaFilesAreEmbedded(t *testing.T) {
	// embedded FS 里的路径是 slash 分隔的 "schema/xxx.json"
	entries, err := schemaFS.ReadDir("schema")
	if err != nil {
		t.Fatalf("embedded schema 目录读不到: %v", err)
	}
	if len(entries) < len(KnownDataTypes()) {
		t.Errorf("embedded schema 数 %d 少于词表 %d", len(entries), len(KnownDataTypes()))
	}
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".json")
		if _, ok := ParseDataType(name); !ok {
			t.Errorf("embedded schema %q 不对应任何 dataType", e.Name())
		}
	}
}
