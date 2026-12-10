package profilecache

import (
	"context"
	"errors"
	"testing"
	"time"

	"nongyu-backend-plus/internal/platform"
)

type fakeUserRepo struct {
	platform.UserRepo
	users map[int64]platform.User
	err   error
}

func (f fakeUserRepo) ByID(_ context.Context, id int64) (platform.User, error) {
	if f.err != nil {
		return platform.User{}, f.err
	}
	u, ok := f.users[id]
	if !ok {
		return platform.User{}, errors.New("not found")
	}
	return u, nil
}

type fakeBriefReader struct {
	briefs map[string]platform.StudentBrief
	err    error
	calls  *int
}

func (f fakeBriefReader) Brief(_ context.Context, studentNo string) (platform.StudentBrief, error) {
	if f.calls != nil {
		*f.calls++
	}
	if f.err != nil {
		return platform.StudentBrief{}, f.err
	}
	b, ok := f.briefs[studentNo]
	if !ok {
		return platform.StudentBrief{}, errors.New("no profile")
	}
	return b, nil
}

func TestResolver_ResolvesCollegeAndGrade(t *testing.T) {
	users := fakeUserRepo{users: map[int64]platform.User{
		42: {ID: 42, StudentNo: "2022001"},
	}}
	briefs := fakeBriefReader{briefs: map[string]platform.StudentBrief{
		"2022001": {StudentNo: "2022001", College: "计算机学院", Grade: "2022"},
	}}

	resolve := New(users, briefs)
	b, ok := resolve(context.Background(), 42)
	if !ok {
		t.Fatal("应解析出画像")
	}
	if b.College != "计算机学院" || b.Grade != "2022" {
		t.Fatalf("画像不符：%+v", b)
	}
}

func TestResolver_NoStudentNoFailsClosed(t *testing.T) {
	users := fakeUserRepo{users: map[int64]platform.User{
		7: {ID: 7, StudentNo: ""},
	}}
	resolve := New(users, fakeBriefReader{})

	if _, ok := resolve(context.Background(), 7); ok {
		t.Fatal("无学号账号不该解析出画像")
	}
}

func TestResolver_TemporaryFailureIsNotCached(t *testing.T) {
	users := fakeUserRepo{users: map[int64]platform.User{
		42: {ID: 42, StudentNo: "2022001"},
	}}
	calls := 0
	briefs := fakeBriefReader{
		briefs: map[string]platform.StudentBrief{},
		err:    errors.New("db down"),
		calls:  &calls,
	}
	resolve := New(users, briefs)

	_, _ = resolve(context.Background(), 42)
	_, _ = resolve(context.Background(), 42)
	if calls != 2 {
		t.Fatalf("临时故障不该被缓存，画像接口应被调 2 次，实际 %d 次", calls)
	}
}

func TestResolver_CachesSuccessfulLookup(t *testing.T) {
	users := fakeUserRepo{users: map[int64]platform.User{
		42: {ID: 42, StudentNo: "2022001"},
	}}
	calls := 0
	briefs := fakeBriefReader{
		briefs: map[string]platform.StudentBrief{
			"2022001": {College: "计算机学院", Grade: "2022"},
		},
		calls: &calls,
	}
	resolve := New(users, briefs)

	for i := 0; i < 5; i++ {
		if _, ok := resolve(context.Background(), 42); !ok {
			t.Fatal("应解析出画像")
		}
	}
	if calls != 1 {
		t.Fatalf("成功结果应缓存，5 次解析应只调 1 次，实际 %d 次", calls)
	}
}

func TestNew_NilDepsReturnsNil(t *testing.T) {
	if New(nil, fakeBriefReader{}) != nil {
		t.Fatal("缺 UserRepo 应返回 nil")
	}
	if New(fakeUserRepo{}, nil) != nil {
		t.Fatal("缺 BriefReader 应返回 nil")
	}
}

func TestCache_Expires(t *testing.T) {
	c := &cache{m: map[int64]entry{}}
	c.put(1, entry{
		brief: platform.StudentBrief{College: "旧学院"},
		found: true,
	})

	if e, ok := c.get(1); !ok || e.brief.College != "旧学院" {
		t.Fatal("刚写入应命中")
	}

	c.mu.Lock()
	e := c.m[1]
	e.at = time.Now().Add(-10 * time.Minute)
	c.m[1] = e
	c.mu.Unlock()

	if _, ok := c.get(1); ok {
		t.Fatal("超过 TTL 应视为未命中")
	}
}
