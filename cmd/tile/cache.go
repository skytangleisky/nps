package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/astaxie/beego/logs"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"golang.org/x/sync/singleflight"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

type Config struct {
	Addr        string   `json:"addr"`
	RootDir     string   `json:"rootDir"`
	Suffix      string   `json:"suffix"`
	ContentType string   `json:"contentType"`
	Proxy       *string  `json:"proxy,omitempty"`
	TileUrls    []string `json:"tileUrls"`
	Disabled    *bool    `json:"disabled,omitempty"`
}

type Result struct {
	StatusCode int
	Message    string
}

var count int64 = 0
var sf singleflight.Group

func loadConfig(path string) ([]Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// 先尝试数组
	var cfgs []Config
	if err := json.Unmarshal(data, &cfgs); err == nil {
		return cfgs, nil
	}

	// 再尝试单对象
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	return []Config{cfg}, nil
}

// 构建 HTTP client（支持代理）
func buildClient(proxy *string) *http.Client {
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}

	if proxy != nil && *proxy != "" {
		uProxy, err := url.Parse(*proxy)
		if err != nil {
			log.Println("proxy parse error:", err)
		} else {
			transport.Proxy = http.ProxyURL(uProxy)
		}
	}

	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
	}
}

func expandPath(p string) string {
	if strings.HasPrefix(p, "~") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[1:])
	}

	path, err := filepath.Abs(p)
	if err != nil {
		log.Fatal(err)
	}

	return path
}

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return filepath.Dir(exe)
}

// ResolvePath 统一路径解析
func ResolvePath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}

	base := exeDir()

	if strings.HasPrefix(p, "./") {
		return filepath.Join(base, p[2:])
	}

	if p == "." {
		return base
	}

	return filepath.Join(base, p)
}

// 处理瓦片请求
var process = func(
	w http.ResponseWriter,
	r *http.Request,
	rootDir string,
	tileUrl string,
	suffix string,
	client *http.Client,
) {
	current := atomic.AddInt64(&count, 1)
	logs.Alert(fmt.Sprintf("\u001B[92m%d\u001B[0m", current))
	defer func() {
		current := atomic.AddInt64(&count, -1)
		logs.Alert(fmt.Sprintf("\u001B[91m%d\u001B[0m", current))
	}()

	query := r.URL.Query()

	z := query.Get("z")
	y := query.Get("y")
	x := query.Get("x")

	file := filepath.Join(rootDir, z, y, x+suffix)

	// singleflight 内部只负责获取和缓存数据
	// 不允许在回调中操作 ResponseWriter
	f, err, _ := sf.Do(file, func() (interface{}, error) {

		// 检查本地缓存
		if _, err := os.Stat(file); err == nil {
			return nil, nil
		}

		tmpUrl := strings.ReplaceAll(tileUrl, "{x}", x)
		tmpUrl = strings.ReplaceAll(tmpUrl, "{y}", y)
		tmpUrl = strings.ReplaceAll(tmpUrl, "{z}", z)

		// 使用独立 Context，避免某个客户端断开连接
		// 导致其他等待同一瓦片的请求失败
		ctx, cancel := context.WithTimeout(
			context.Background(),
			30*time.Second,
		)
		defer cancel()

		req, err := http.NewRequestWithContext(
			ctx,
			http.MethodGet,
			tmpUrl,
			nil,
		)
		if err != nil {
			return nil, err
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		// 上游请求失败，返回结果而不是直接写入 HTTP 响应
		if resp.StatusCode != http.StatusOK {
			return Result{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("bad status: %d", resp.StatusCode),
			}, nil
		}

		// 创建缓存目录
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			return nil, err
		}

		// 写入临时文件
		tmp := file + ".tmp"

		fileHandle, err := os.Create(tmp)
		if err != nil {
			return nil, err
		}

		_, err = io.Copy(fileHandle, resp.Body)
		closeErr := fileHandle.Close()

		if err != nil {
			os.Remove(tmp)
			return nil, err
		}

		if closeErr != nil {
			os.Remove(tmp)
			return nil, closeErr
		}

		// 临时文件重命名为正式缓存文件
		if err := os.Rename(tmp, file); err != nil {
			os.Remove(tmp)
			return nil, err
		}

		return nil, nil
	})

	// 每个请求独立处理响应
	if err != nil {
		logs.Error(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// 处理上游 HTTP 状态码
	if result, ok := f.(Result); ok {
		http.Error(w, result.Message, result.StatusCode)
		return
	}

	// 返回本地缓存文件
	http.ServeFile(w, r, file)
}

func main() {
	configPath := flag.String("config", "./config.json", "配置文件路径")
	flag.Parse()

	log.SetFlags(log.Llongfile | log.Lmicroseconds | log.Ldate)

	path := ResolvePath(*configPath)

	cfgs, err := loadConfig(path)
	if err != nil {
		log.Fatal(err)
	}

	for _, cfg := range cfgs {
		cfg := cfg

		if cfg.Disabled != nil && *cfg.Disabled {
			continue
		}

		go func() {
			rootDir := expandPath(cfg.RootDir)

			log.SetFlags(log.Llongfile | log.Lmicroseconds | log.Ldate)

			client := buildClient(cfg.Proxy)

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

				// CORS
				w.Header().Set("Access-Control-Allow-Origin", "*")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")

				// OPTIONS 请求
				if r.Method == http.MethodOptions {
					w.WriteHeader(http.StatusOK)
					return
				}

				// 只允许 GET
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}

				if len(cfg.TileUrls) == 0 {
					http.Error(w, "no tile url configured", http.StatusInternalServerError)
					return
				}

				w.Header().Set("Content-Type", cfg.ContentType)

				tileUrl := cfg.TileUrls[rand.Intn(len(cfg.TileUrls))]

				process(
					w,
					r,
					rootDir,
					tileUrl,
					cfg.Suffix,
					client,
				)
			})

			log.Println(
				"rootDir:", rootDir,
				"Server running at", cfg.Addr,
			)

			err := http.ListenAndServe(
				cfg.Addr,
				h2c.NewHandler(handler, &http2.Server{}),
			)

			if err != nil {
				log.Fatal(err)
			}
		}()
	}

	select {}
}
