// crawl-submit 是爬虫的回灌入口：把 JSON 活动批量写入 feed_items。
//
// ## 为什么单独做一个二进制而不是让爬虫直接连库
//
// 复用 feed.Service.SubmitActivities 意味着爬取入库与客户端回灌
// 走**同一条逻辑**：同样的字段校验、同样的联系方式提取、同样的分层、
// 同样的幂等键。若爬虫自己写 SQL，两条路径迟早会漂移
// （改了一边忘另一边）。
//
// ## 用法
//
//	go build -o bin/crawl-submit ./cmd/crawl-submit
//	bin/crawl-submit -payload activities.json
//
// 输入格式与 POST /feed/secondclass/activities 的请求体一致：
//
//	{"activities": [ {ActivityInput}, ... ]}
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/feed"
	feedstore "nongyu-backend-plus/internal/content/feed/store"
)

func main() {
	payloadPath := flag.String("payload", "", "回灌请求体 JSON 路径")
	batchSize := flag.Int("batch", 50, "每批写入条数")
	flag.Parse()

	if *payloadPath == "" {
		fmt.Fprintln(os.Stderr, "需要 -payload <json 文件>")
		os.Exit(2)
	}

	raw, err := os.ReadFile(*payloadPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读文件失败: %v\n", err)
		os.Exit(1)
	}

	var req struct {
		Activities []feed.ActivityInput `json:"activities"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		fmt.Fprintf(os.Stderr, "解析 JSON 失败: %v\n", err)
		os.Exit(1)
	}
	if len(req.Activities) == 0 {
		fmt.Println("accepted=0 skipped=0（空输入）")
		return
	}

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "缺少 DATABASE_URL 环境变量")
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连库失败: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	repo, err := feedstore.NewFeedPGRepo(ctx, pool, time.Now)
	if err != nil {
		fmt.Fprintf(os.Stderr, "构造仓储失败: %v\n", err)
		os.Exit(1)
	}
	svc := feed.New(repo)

	// 分批写入：单批太大时一次事务过重，分批还能让进度可见。
	totalAccepted, totalSkipped := 0, 0
	var reasons []string
	for start := 0; start < len(req.Activities); start += *batchSize {
		end := start + *batchSize
		if end > len(req.Activities) {
			end = len(req.Activities)
		}
		// 爬虫是**受信来源**：不使用回灌票据（票据约束的是客户端提交），
		// userID 传 0、via 标为 crawler，与用户回灌在库里可区分。
		res, err := svc.SubmitActivities(ctx, 0, feed.ViaCrawler, req.Activities[start:end])
		if err != nil {
			fmt.Fprintf(os.Stderr, "回灌第 %d~%d 条失败: %v\n", start, end, err)
			os.Exit(1)
		}
		totalAccepted += res.Accepted
		totalSkipped += res.Skipped
		reasons = append(reasons, res.Reasons...)
	}

	fmt.Printf("accepted=%d skipped=%d\n", totalAccepted, totalSkipped)
	if len(reasons) > 0 {
		fmt.Println("跳过原因:")
		for i, r := range reasons {
			if i >= 10 {
				fmt.Printf("  ...（共 %d 条）\n", len(reasons))
				break
			}
			fmt.Println("  -", r)
		}
	}
}
