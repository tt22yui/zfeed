// 竹简 zfeed — 极简、单容器、自托管 RSS 阅读器。
//
// 一个进程、一个 SQLite 文件、一个端口。没有账号体系，只服务局域网内的使用者。
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tt22yui/zfeed/internal/config"
	"github.com/tt22yui/zfeed/internal/lockfile"
	"github.com/tt22yui/zfeed/internal/privilege"
	"github.com/tt22yui/zfeed/internal/server"
	"github.com/tt22yui/zfeed/internal/store"
)

//go:embed VERSION
var versionFallback string

// version 由构建时通过 -ldflags "-X main.version=..." 注入。
//
// 没有注入时（本地直接 go build / go run）回退到仓库根的 VERSION 文件 ——
// 这样任何本地产物也能报出真实版本，而不是一个查不到出处的 "dev"。
var version string

func init() {
	if strings.TrimSpace(version) == "" {
		version = strings.TrimSpace(versionFallback)
	}
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "探测本机 /healthz 后退出（供容器 HEALTHCHECK 使用）")
	showVersion := flag.Bool("version", false, "打印版本后退出")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}
	if *healthcheck {
		os.Exit(probeHealth())
	}

	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "zfeed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := config.Load()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)
	logger.Info("启动竹简", "version", version, "config", cfg.String())
	if cfg.TokenEnabled() {
		// 令牌已真正生效（internal/server.tokenGate）。这里打 Warn 是为了
		// 让人一眼确认「我设的令牌到底起作用没有」，顺带提醒首次访问要加
		// ?token=…，否则会被 401 挡在门外。
		logger.Warn("访问令牌已启用", "hint", "首次访问请在地址后加 ?token=…，之后靠 cookie 免输")
	}

	// 数据目录自愈：容器以 root 启动（bind mount 会遮住镜像层里的属主），
	// 这里把数据目录交给运行用户并立刻降权，所以必须排在 lockfile.Acquire
	// 之前 —— 那是本进程第一个写 /data 的动作。降权之后本函数不再有任何
	// 提权路径，HTTP 服务与抓取 worker 全部以 nonroot 运行。
	if err := privilege.Prepare(cfg.DataDir); err != nil {
		return err
	}
	if privilege.Dropped() {
		logger.Info("已切换到运行用户", "uid", privilege.RunUID, "gid", privilege.RunGID)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	release, err := lockfile.Acquire(filepath.Join(cfg.DataDir, "zfeed.lock"))
	if err != nil {
		return err
	}
	defer release()

	st, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		return err
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Warn("关闭数据库失败", "err", err)
		}
	}()

	srv, err := server.New(cfg, st, logger, version)
	if err != nil {
		return err
	}

	httpSrv := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	for _, url := range listenURLs(cfg.Port) {
		logger.Info("可以访问", "url", url)
	}

	serverErr := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	go vacuumLoop(ctx, st, logger)

	// 抓取调度器：后台按 feeds.next_fetch_at 扫描到期源，worker 池并发抓取。
	// 用协程起、不阻塞主流程 —— Run 只在 ctx 结束时返回，放在主 goroutine 会
	// 让 ListenAndServe 跑不起来。启动日志（worker 数 / tick 间隔）由 syncjob
	// 自己打，这里不重复。
	go srv.RunScheduler(ctx)

	select {
	case err := <-serverErr:
		return fmt.Errorf("HTTP 服务: %w", err)
	case <-ctx.Done():
		logger.Info("收到退出信号，准备关闭")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("关闭 HTTP 服务: %w", err)
	}

	logger.Info("已退出")
	return nil
}

// vacuumLoop 回收空闲页：启动时一次 + 之后每 24h 一次（PLAN §5.6）。
//
// 裁旧只是删行，db 文件不会自动变小；靠 auto_vacuum=INCREMENTAL 配合这个循环
// 慢慢把空闲页还回去。不做全库 VACUUM —— 那会整库重写，大库时卡住几十秒。
//
// 启动时补一次是必要的：进程可能因为升级/重启一天内起来好几次，若只靠 24h
// ticker，一次短命进程的删除永远等不到回收；反过来，隔几天没重启的进程也只
// 需要这一次补偿。
func vacuumLoop(ctx context.Context, st *store.Store, logger *slog.Logger) {
	if err := st.IncrementalVacuum(ctx); err != nil {
		logger.Warn("启动时回收空闲页失败", "err", err)
	} else {
		logger.Info("启动时回收空闲页")
	}

	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := st.IncrementalVacuum(ctx); err != nil {
				logger.Warn("每日回收空闲页失败", "err", err)
			} else {
				logger.Info("每日回收空闲页")
			}
		}
	}
}

// probeHealth 给容器 HEALTHCHECK 用：没有 shell 的 distroless 镜像里，
// 只能用二进制自己探测。
func probeHealth() int {
	port := os.Getenv("ZFEED_PORT")
	if port == "" {
		port = "9080"
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

// listenURLs 列出可访问地址，省得使用者自己去查本机 IP。
// 只列私有网段，跳过回环、链路本地与虚拟网卡，避免日志刷屏。
func listenURLs(port string) []string {
	urls := []string{"http://localhost:" + port}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return urls
	}
	seen := make(map[string]bool, len(addrs))
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil || !ip4.IsPrivate() {
			continue
		}
		s := ip4.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		urls = append(urls, "http://"+s+":"+port)
	}
	return urls
}
