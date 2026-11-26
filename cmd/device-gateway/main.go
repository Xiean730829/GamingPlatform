// device-gateway 是设备接入网关的最小验证服务。
//
// 它复刻灵矽设备侧的 WebSocket 协议，用来验证三件事：
// 1. 盒子能否连上我们（hello → welcome）
// 2. 我们能否收到盒子的音频（listen start/stop + 二进制帧）
// 3. 我们推音频盒子能否出声（tts start → 帧 → tts stop）
//
// 用法：
//
//	device-gateway -addr 127.0.0.1:18770 -record-dir ./data/captures
//
// 然后在灵矽管理端把测试盒子的 DebugWebsocketURL 指向 ws://<本机IP>:18770。
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Xiean730829/GamingPlatform/internal/gateway"
)

const (
	shutdownTimeout = 5 * time.Second
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18770", "监听地址；接真机时用 0.0.0.0:18770")
	recordDir := flag.String("record-dir", "./data/captures", "设备录音落盘目录，留空表示不落盘")
	origins := flag.String("origins", "", "允许的 Origin，逗号分隔；留空不限制（仅限内网验证）")
	relay := flag.Bool("relay", false, "开启边说边传：一台设备的音频实时复制给其他在线设备")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg := gateway.Config{
		Addr:      *addr,
		RecordDir: *recordDir,
		Relay:     *relay,
		Logger:    logger,
	}
	if *origins != "" {
		for _, origin := range strings.Split(*origins, ",") {
			if origin = strings.TrimSpace(origin); origin != "" {
				cfg.AllowedOrigins = append(cfg.AllowedOrigins, origin)
			}
		}
	}

	srv := gateway.New(cfg)
	if err := srv.Prepare(); err != nil {
		logger.Error("准备落盘目录失败", "dir", cfg.RecordDir, "error", err)
		os.Exit(1)
	}

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("设备网关启动",
			"addr", cfg.Addr,
			"record_dir", cfg.RecordDir,
			"relay", cfg.Relay,
			"ws_url", "ws://"+cfg.Addr,
			"devices_api", "http://"+cfg.Addr+"/api/devices",
			"say_api", "POST http://"+cfg.Addr+"/api/say?device=<id>",
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP 服务异常退出", "error", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("正在关闭设备网关")
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		logger.Warn("关闭超时", "error", err)
	}
}
