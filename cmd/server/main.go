// 命令入口：nongyu-backend-plus 的唯一可执行程序。
//
// 只做三件事：读配置 → 装配 App → 启动并优雅关停。
// 业务逻辑一律不写在这里；新增业务域时只需在 internal/app 装配层接线。
package main

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"nongyu-backend-plus/internal/app"
	"nongyu-backend-plus/internal/config"
)

func main() {
	// 用临时 logger 读配置：日志级别本身来自配置，所以必须先加载配置才能建正式 logger。
	// 这段时间的日志（配置加载失败）用 info 级别兜底，不会丢。
	boot := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.Load()
	if err != nil {
		boot.Error("配置加载失败", "err", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)
	// 字段名不能叫 "level"：slog 的 JSON handler 已经用 level 表示日志级别，
	// 同名会产出两个 "level" 键，解析方（日志平台/ELK）取到哪个不确定。
	logger.Info("日志已初始化", "logLevel", cfg.LogLevel)

	application, err := app.New(cfg, logger)
	if err != nil {
		logger.Error("装配失败", "err", err)
		os.Exit(1)
	}

	// 在独立 goroutine 启动 HTTP；主 goroutine 只等退出信号。
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("服务启动", "addr", cfg.Addr)
		if err := application.Run(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	// 等待 SIGINT / SIGTERM，或服务器自身出错。
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-quit:
		logger.Info("收到退出信号，开始优雅关停", "signal", sig.String())
	case err := <-serverErr:
		logger.Error("服务异常退出", "err", err)
		os.Exit(1)
	}

	// 优雅关停：给在途请求一个结束窗口，超时则强制退出。
	shutdownTimeout := time.Duration(cfg.ShutdownTimeoutSec) * time.Second
	if err := application.Shutdown(shutdownTimeout); err != nil {
		logger.Error("优雅关停失败", "err", err)
		os.Exit(1)
	}
	logger.Info("已安全退出")
}

// newLogger 按 LOG_LEVEL 构造进程 logger（JSON 输出到 stdout）。
//
// 级别解析失败**不退出进程**：配置写错一个词就让服务起不来，
// 代价远大于收益。回落到 info 并打一条 warn，让人能从日志里看到自己写错了。
//
// 认的写法与 slog 一致：debug / info / warn / error（大小写不敏感）。
func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		lvl = slog.LevelInfo
		l := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
		l.Warn("LOG_LEVEL 无法识别，已回落到 info", "given", level, "hint", "debug/info/warn/error")
		return l
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
