package content_test

import (
	"testing"
	"time"

	"nongyu-backend-plus/internal/content"
)

func TestHotScore_ZeroEngagementOrdersByFreshness(t *testing.T) {
	newer := content.HotScore(content.Metrics{}, 1*time.Hour, content.DefaultPostPrior)
	older := content.HotScore(content.Metrics{}, 5*time.Hour, content.DefaultPostPrior)
	if newer <= older {
		t.Fatalf("0 互动时新帖分数应高于旧帖：newer=%v older=%v", newer, older)
	}
}

func TestHotScore_EngagementWeightsAndTimeDecay(t *testing.T) {
	age := 3 * time.Hour
	clickOnly := content.HotScore(content.Metrics{Clicks: 10}, age, content.DefaultPostPrior)
	likeOnly := content.HotScore(content.Metrics{Likes: 10}, age, content.DefaultPostPrior)
	replyOnly := content.HotScore(content.Metrics{Replies: 10}, age, content.DefaultPostPrior)
	favOnly := content.HotScore(content.Metrics{Favorites: 10}, age, content.DefaultPostPrior)

	if !(clickOnly < likeOnly && likeOnly < replyOnly && replyOnly < favOnly) {
		t.Fatalf("权重顺序应为 click < like < reply < favorite，实际 %v / %v / %v / %v",
			clickOnly, likeOnly, replyOnly, favOnly)
	}

	// 同互动下时间越久分数越低
	freshHot := content.HotScore(content.Metrics{Likes: 20, Replies: 5}, 2*time.Hour, content.DefaultPostPrior)
	staleHot := content.HotScore(content.Metrics{Likes: 20, Replies: 5}, 72*time.Hour, content.DefaultPostPrior)
	if freshHot <= staleHot {
		t.Fatalf("时间衰减未生效：fresh=%v stale=%v", freshHot, staleHot)
	}
}

func TestHotScore_NegativeInputsClamped(t *testing.T) {
	s := content.HotScore(content.Metrics{Clicks: -5, Likes: -1}, -2*time.Hour, -1)
	if s != 0 {
		t.Fatalf("负值入参应被钳位为 0，实际 %v", s)
	}
}
