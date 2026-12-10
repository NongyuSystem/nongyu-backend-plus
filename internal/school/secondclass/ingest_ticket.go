package secondclass

// 回灌票据（ingest ticket）：把「客户端有权回灌」这件事做成可验证的凭证。
//
// ## 为什么需要它
//
// 回灌端点 POST /feed/secondclass/activities 的输入全部来自客户端，
// 后端零出站、无法核实内容真伪。没有票据时，任何人登录后都能无限提交
// 任意 id / 任意标题 / 任意联系方式——「免费领二课分，加群 X」这类
// 伪造活动可以直接进流并被所有人看到。
//
// 票据不解决「内容真伪」（那要靠管理员人工核对），它解决的是：
//   - **可追溯**：每次回灌都能追到是谁、什么时候拿的票、提交了多少条
//   - **有节奏限制**：票有有效期，且严格一次性，无法囤积后集中灌库
//   - **不能挪用**：票里绑了签发者 uid，A 的票不能替 B 提交
//
// ## 为什么是「一次性」而不是「限次」
//
// 维护者 2026-12-10 拍板：严格一次性，用掉就废。
// 代价是客户端必须一次提交完（单次上限 200 条 = i川农 10 页），
// 换来的是最干净的语义：一张票 = 一次提交，事后可精确对账。
//
// ## 为什么 nonce 要落库而不是只用缓存
//
// 缓存层在未配 Redis 时会降级为空，那时「一次性」就无法保证。
// 落库后即使没有缓存，同 nonce 的第二次消费也会被 UNIQUE 拦住。

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// ingestTicketTTL 是票据有效期。
	//
	// 为什么 15 分钟：客户端拿到配方后要直连二课平台取数，
	// 单页 20 条、10 页也就几十秒；15 分钟留足重试与弱网余量。
	// 再长会让「囤票」变得可行。
	ingestTicketTTL = 15 * time.Minute

	// ingestTicketMaxSkew 允许的时钟偏移（签发票据时不做严格时钟校验，
	// 只校验 exp；这里留作将来扩展）。
	ingestTicketMaxSkew = 2 * time.Minute

	// ingestTicketNonceLen 是 nonce 的字节长度（base64url 前）。
	ingestTicketNonceLen = 18
)

// 票据相关哨兵错误，供 handler 映射成稳定错误码。
var (
	ErrIngestTicketMissing = errors.New("secondclass: 缺少回灌票据")
	ErrIngestTicketInvalid = errors.New("secondclass: 回灌票据无效")
	ErrIngestTicketExpired = errors.New("secondclass: 回灌票据已过期")
	ErrIngestTicketUsed    = errors.New("secondclass: 回灌票据已被使用")
	ErrIngestTicketUser    = errors.New("secondclass: 回灌票据不属于当前用户")
	ErrIngestTicketScope   = errors.New("secondclass: 回灌票据不适用于该操作")
)

// ingestTicketClaims 是票据的载荷（明文部分，由签名保护）。
type ingestTicketClaims struct {
	// UID 是签发对象。回灌时必须是当前登录用户，否则是挪用。
	UID string `json:"uid"`
	// DT 是这张票允许回灌的 dataType（当前只用 actList）。
	DT string `json:"dt"`
	// Nonce 是随机段，落库做一次性消费判定。
	Nonce string `json:"nonce"`
	// IAT 是签发时刻（unix 秒）。
	IAT int64 `json:"iat"`
	// EXP 是过期时刻（unix 秒）。
	EXP int64 `json:"exp"`
}

// IngestTicketLedger 是票据账本：登记 + 原子消费。
//
// 签发（Issue）与消费（Consume）的调用方不同（cacheMiss 签发、回灌端点消费），
// 放在同一个接口是因为它们操作同一张表，拆开只会让装配层多注入一次。
type IngestTicketLedger interface {
	// Issue 登记一张新签发的票据。
	Issue(nonce, userID, dataType string, issuedAt, expiresAt time.Time) error
	// Consume 原子地把票据标记为已用。
	//
	// 返回：
	//   - ErrIngestTicketUsed  已被用过
	//   - ErrIngestTicketExpired 已过期
	//   - ErrIngestTicketMissing 不存在
	// 成功时返回票据绑定的 userID，供调用方核对是否为当前用户。
	Consume(nonce string, now time.Time) (userID string, err error)
	// MarkAccepted 回填本次提交成功的条数（消费后调用，失败不影响入库）。
	MarkAccepted(nonce string, accepted int) error
}

// ingestSigner 负责票据的签发与验签（无状态 HMAC）。
type ingestSigner struct {
	key []byte
}

// newIngestSigner 用签名密钥派生出票据专用密钥。
//
// 为什么派生而不是直接用：APP_SIGNING_KEYS 用于请求签名，
// 用途混在一个密钥上会让「请求签名泄露」连带影响「回灌票据」。
// HMAC 派生（key = HMAC(master, "secondclass-ingest")）是标准做法，
// 且不需要额外配置项。
func newIngestSigner(masterKey []byte) *ingestSigner {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("secondclass-ingest-ticket-v1"))
	return &ingestSigner{key: mac.Sum(nil)}
}

// Issue 签发一张票据。
func (s *ingestSigner) Issue(uid, dataType string, now time.Time) (string, ingestTicketClaims, error) {
	nonce, err := randomNonce(ingestTicketNonceLen)
	if err != nil {
		return "", ingestTicketClaims{}, fmt.Errorf("secondclass: 生成 nonce 失败：%w", err)
	}
	claims := ingestTicketClaims{
		UID:   uid,
		DT:    dataType,
		Nonce: nonce,
		IAT:   now.Unix(),
		EXP:   now.Add(ingestTicketTTL).Unix(),
	}
	token, err := s.sign(claims)
	if err != nil {
		return "", ingestTicketClaims{}, err
	}
	return token, claims, nil
}

// sign 把载荷 encode 后接 HMAC 签名。
func (s *ingestSigner) sign(c ingestTicketClaims) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("secondclass: 编码票据失败：%w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

// Verify 验签并返回载荷。
//
// 只做**签名与格式**校验，不做过期与一次性判定——
// 那两步需要查库，由调用方用 Ledger.Consume 完成。
// 拆开是为了让「格式不对」与「已过期」能映射成不同错误码。
func (s *ingestSigner) Verify(token string) (ingestTicketClaims, error) {
	var out ingestTicketClaims

	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" {
		return out, ErrIngestTicketInvalid
	}

	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	// 定长比较，避免时序侧信道。
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return out, ErrIngestTicketInvalid
	}

	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return out, ErrIngestTicketInvalid
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, ErrIngestTicketInvalid
	}
	if out.UID == "" || out.Nonce == "" || out.EXP == 0 {
		return out, ErrIngestTicketInvalid
	}
	return out, nil
}

// randomNonce 生成 base64url 随机串。
func randomNonce(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
