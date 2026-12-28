package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"zhishi/web/internal/catalog"
)

//go:embed static
var resources embed.FS

func env(name, fallback string) string {
	if s := os.Getenv(name); s != "" {
		return s
	}
	return fallback
}

func closeResource(c io.Closer) {
	if err := c.Close(); err != nil {
		log.Print("关闭资源失败")
	}
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		client := &http.Client{Timeout: 3 * time.Second}
		addr := env("LISTEN_ADDR", ":8080")
		if strings.HasPrefix(addr, ":") {
			addr = "127.0.0.1" + addr
		}
		res, err := client.Get("http://" + addr + "/healthz")
		if err != nil {
			log.Fatal("服务尚未就绪")
		}
		closeResource(res.Body)
		if res.StatusCode != 200 {
			log.Fatal("服务尚未就绪")
		}
		return
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func validateWebPassword(password string) error {
	if len(password) < 8 || len(password) > 256 {
		return errors.New("WEB_PASSWORD 长度须为 8–256 字节")
	}
	return nil
}

func run() error {
	password := os.Getenv("WEB_PASSWORD")
	if err := validateWebPassword(password); err != nil {
		return err
	}
	host := strings.ToLower(strings.TrimSpace(env("ZLIB_HOST", defaultBookHost)))
	if !validHost(host) {
		return errors.New("ZLIB_HOST 须填写受信任的 HTTPS 镜像域名，不带协议、路径和端口")
	}
	rootPath := env("DOWNLOAD_ROOT", "./books")
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("打开下载根目录: %w", err)
	}
	defer closeResource(root)
	if err = writable(root); err != nil {
		return fmt.Errorf("下载根目录无法写入: %w", err)
	}
	store, err := settingsStore(env("DATA_DIR", "./data"), password, host)
	if err != nil {
		return fmt.Errorf("初始化配置目录: %w", err)
	}
	prefs, err := store.load()
	if err != nil {
		return err
	}
	if err = validateFolder(prefs.Folder); err != nil {
		return err
	}
	static, err := fs.Sub(resources, "static")
	if err != nil {
		return err
	}
	client := outboundClient()
	sourceFor := func(host string) bookSource {
		return catalog.Client{Host: host, HTTP: client}
	}
	queue := newDownloads(root)
	app := newApp(sourceFor, queue, store, prefs, password)
	server := &http.Server{Addr: env("LISTEN_ADDR", ":8080"), Handler: app.routes(static), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 55 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); queue.run(ctx) }()
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.ListenAndServe() }()
	log.Print("芝士读书已启动，监听 ", server.Addr)
	select {
	case err = <-serveDone:
		stop()
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = server.Shutdown(shutdown)
		cancel()
		if err != nil {
			closeResource(server)
		}
	}
	<-workerDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
