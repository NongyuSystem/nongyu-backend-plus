package bridge

// PU token 的存储桥（装配层）。
//
// 职责：把 platform.TicketStore（只认裸密文）适配成 secondclass.PUTokenStore
// （认明文 token），加密/解密在这一层完成。
//
// 为什么密钥留在这里而不是 store：与 WebVPN 票同一处理。
// 持久化层永远只碰密文，密钥只在装配层由 .env 派生一次出现。

import (
	"context"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// PUTokenStore 把 platform.TicketStore 适配成 secondclass.PUTokenStore。
type PUTokenStore struct {
	store platform.TicketStore
	box   platform.Cipher
}

// NewPUTokenStore 构造 PU token 存储桥。
func NewPUTokenStore(store platform.TicketStore, box platform.Cipher) PUTokenStore {
	return PUTokenStore{store: store, box: box}
}

func (s PUTokenStore) Put(ctx context.Context, userID, token string, expiresAt time.Time) error {
	sealed, err := s.box.Seal([]byte(token))
	if err != nil {
		return err
	}
	return s.store.Put(ctx, userID, sealed, expiresAt)
}

func (s PUTokenStore) Get(ctx context.Context, userID string) (string, time.Time, error) {
	sealed, exp, err := s.store.Get(ctx, userID)
	if err != nil {
		return "", time.Time{}, err
	}
	plain, err := s.box.Open(sealed)
	if err != nil {
		// 解密失败按「没有」处理：密文损坏等价于不可用，
		// 让客户端重交一次，而不是把内部错误暴露出去。
		return "", time.Time{}, platform.ErrNotFound
	}
	return string(plain), exp, nil
}

func (s PUTokenStore) Delete(ctx context.Context, userID string) error {
	return s.store.Delete(ctx, userID)
}
