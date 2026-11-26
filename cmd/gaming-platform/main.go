// Command gaming-platform 启动游戏大厅平台服务，当前承载原声池和故事链。
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Xiean730829/GamingPlatform/internal/api"
	"github.com/Xiean730829/GamingPlatform/internal/media"
	"github.com/Xiean730829/GamingPlatform/internal/pool"
	"github.com/Xiean730829/GamingPlatform/internal/story"
	_ "modernc.org/sqlite"
)

func main() {
	if err := run(); err != nil {
		slog.Error("服务退出", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("http", "127.0.0.1:18788", "HTTP 监听地址")
	dataDir := flag.String("data", "data", "索引数据库与音频副本目录")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := os.MkdirAll(*dataDir, 0o750); err != nil {
		return err
	}

	mediaStore, err := media.Open(filepath.Join(*dataDir, "objects"))
	if err != nil {
		return err
	}

	dbPath := filepath.Join(*dataDir, "index.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"

	poolStore, err := pool.Open(ctx, dbPath)
	if err != nil {
		return err
	}
	defer poolStore.Close()

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	storyStore, err := story.NewStore(db)
	if err != nil {
		return err
	}

	if err := initDefaultThemes(ctx, storyStore); err != nil {
		logger.Warn("初始化默认主题失败", "err", err)
	}

	server := &http.Server{
		Addr:              *addr,
		Handler:           api.New(pool.New(poolStore, mediaStore), mediaStore, logger).WithStoryStore(storyStore).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("关闭 HTTP 服务", "err", err)
		}
	}()

	logger.Info("游戏大厅平台已启动", "addr", *addr, "data", *dataDir, "modules", "voice-pool,story-chain")
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func initDefaultThemes(ctx context.Context, store *story.Store) error {
	themes := []*story.Theme{
		{
			ID:         "forest-adventure",
			GameID:     "story-relay",
			Title:      "森林冒险",
			Background: "在一片神秘的森林里，有一张藏宝图...",
			Tags:       []string{"冒险", "森林"},
			IsActive:   true,
		},
	}

	for _, theme := range themes {
		if err := store.CreateTheme(ctx, theme); err != nil {
			continue
		}
	}
	return nil
}
