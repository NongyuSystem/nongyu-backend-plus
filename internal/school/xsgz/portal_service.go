package xsgz

// PortalService：学工 PC 子应用（请假 / 走读 / 文件查询）的服务层。
//
// 与 SignTaskService 的差别：PC 子应用要求 token 的「大厅上下文」，所以每个新换的
// token 都要先走一次 EnterHall（checkUserAndGetUserLevel + enterHall）。token 在
// 进程内缓存 10 分钟，缓存有效期内 hall 也只需走一次。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// PortalServiceOptions 是 PortalService 的构造参数。
type PortalServiceOptions struct {
	Doer     platform.HTTPDoer
	Tokens   TokenSource
	Logger   *slog.Logger
	BaseURL  string
	TokenTTL time.Duration
	Now      func() time.Time
}

// PortalService 是学工 PC 子应用的服务。
type PortalService struct {
	doer     platform.HTTPDoer
	tokens   TokenSource
	logger   *slog.Logger
	baseURL  string
	ttl      time.Duration
	now      func() time.Time
	mu       sync.Mutex
	tokenMem map[string]cachedToken
}

// NewPortalService 构造 PC 子应用服务。
func NewPortalService(o PortalServiceOptions) (*PortalService, error) {
	if o.Doer == nil {
		return nil, fmt.Errorf("xsgz: PortalService 需要 HTTPDoer")
	}
	if o.Tokens == nil {
		return nil, fmt.Errorf("xsgz: PortalService 需要 TokenSource")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.TokenTTL <= 0 {
		o.TokenTTL = 10 * time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &PortalService{
		doer:     o.Doer,
		tokens:   o.Tokens,
		logger:   o.Logger,
		baseURL:  o.BaseURL,
		ttl:      o.TokenTTL,
		now:      o.Now,
		tokenMem: make(map[string]cachedToken),
	}, nil
}

// ── 文件查询 ────────────────────────────────────────────────────────

func (s *PortalService) FileQueryList(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return FileQueryList(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) FileQueryDetail(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return FileQueryDetail(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) FileQueryResources(ctx context.Context, userID, groupUUID string) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return FileQueryResources(ctx, s.doer, s.baseURL, token, groupUUID)
	})
}

func (s *PortalService) FileQueryPreview(ctx context.Context, userID, resourceUUID string) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return FileQueryPreview(ctx, s.doer, s.baseURL, token, resourceUUID)
	})
}

// ── 请假 ────────────────────────────────────────────────────────────

func (s *PortalService) LeaveConfig(ctx context.Context, userID string) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveConfig(ctx, s.doer, s.baseURL, token)
	})
}

func (s *PortalService) LeaveList(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveList(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) LeaveDetail(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveDetail(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) LeaveApply(ctx context.Context, userID, handleType string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveApply(ctx, s.doer, s.baseURL, token, handleType, body)
	})
}

func (s *PortalService) LeaveModify(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveModify(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) LeaveCancel(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveCancel(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) LeaveReportBack(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveReportBack(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) LeaveUploadAttachment(ctx context.Context, userID, groupID, fileName string, content []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return LeaveUploadAttachment(ctx, s.doer, s.baseURL, token, groupID, fileName, content)
	})
}

// ── 校外住宿（走读）───────────────────────────────────────────────────

func (s *PortalService) DayBoarderBatch(ctx context.Context, userID string) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderBatch(ctx, s.doer, s.baseURL, token)
	})
}

func (s *PortalService) DayBoarderMyApplications(ctx context.Context, userID string) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderMyApplications(ctx, s.doer, s.baseURL, token)
	})
}

func (s *PortalService) DayBoarderDetail(ctx context.Context, userID, uuid string) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderDetail(ctx, s.doer, s.baseURL, token, uuid)
	})
}

func (s *PortalService) DayBoarderApply(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderApply(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) DayBoarderUpdate(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderUpdate(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) DayBoarderNext(ctx context.Context, userID string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderNext(ctx, s.doer, s.baseURL, token, body)
	})
}

func (s *PortalService) DayBoarderSafetyLetterGet(ctx context.Context, userID string) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderSafetyLetterGet(ctx, s.doer, s.baseURL, token)
	})
}

func (s *PortalService) DayBoarderSafetyLetterSave(ctx context.Context, userID, method string, body []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderSafetyLetterSave(ctx, s.doer, s.baseURL, token, method, body)
	})
}

func (s *PortalService) DayBoarderUploadAttachment(ctx context.Context, userID, groupID, fileName string, content []byte) (json.RawMessage, error) {
	return portalWithToken(s, ctx, userID, func(token string) (json.RawMessage, error) {
		return DayBoarderUploadAttachment(ctx, s.doer, s.baseURL, token, groupID, fileName, content)
	})
}

// ── token 缓存 + EnterHall ──────────────────────────────────────────

// portalTokenFor 取可用 token：命中缓存直接用；否则换新 token 并 EnterHall 建立大厅上下文。
func (s *PortalService) portalTokenFor(ctx context.Context, userID string, force bool) (string, error) {
	if !force {
		s.mu.Lock()
		if e, ok := s.tokenMem[userID]; ok && s.now().Before(e.expiresAt) {
			s.mu.Unlock()
			return e.token, nil
		}
		s.mu.Unlock()
	}
	tok, err := s.tokens.Token(ctx, userID)
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", fmt.Errorf("%w：换到的 token 为空", ErrSchoolAuth)
	}
	// PC 子应用需要大厅上下文：没走这一步会返回 500「验证权限异常」。
	if err := EnterHall(ctx, s.doer, s.baseURL, tok); err != nil {
		return "", fmt.Errorf("xsgz: 进入学工大厅失败：%w", err)
	}
	s.mu.Lock()
	s.tokenMem[userID] = cachedToken{token: tok, expiresAt: s.now().Add(s.ttl)}
	s.mu.Unlock()
	return tok, nil
}

func (s *PortalService) dropPortalToken(userID string) {
	s.mu.Lock()
	delete(s.tokenMem, userID)
	s.mu.Unlock()
}

func portalWithToken[T any](s *PortalService, ctx context.Context, userID string, fn func(token string) (T, error)) (T, error) {
	var zero T
	tok, err := s.portalTokenFor(ctx, userID, false)
	if err != nil {
		return zero, err
	}
	out, err := fn(tok)
	if err == nil || !errors.Is(err, ErrUpstreamAuth) {
		return out, err
	}
	s.logger.Warn("学工 PC 子应用 token 被拒，换新 token 重试", "component", "xsgz.portal")
	s.dropPortalToken(userID)
	tok2, err2 := s.portalTokenFor(ctx, userID, true)
	if err2 != nil {
		return zero, err2
	}
	out2, err2 := fn(tok2)
	if err2 != nil && errors.Is(err2, ErrUpstreamAuth) {
		return zero, fmt.Errorf("%w：%v", ErrSchoolAuth, err2)
	}
	return out2, err2
}
