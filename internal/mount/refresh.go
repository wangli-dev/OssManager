package mount

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"OssManager/internal/config"
)

// 刷新请求文件：主界面把改动过的连接名写进去，后台挂载进程每个轮询周期取走并处理。
// 两个进程交替读写同一个文件：写入方先写临时文件再改名覆盖，读取方用改名认领，
// 读取期间新写入的请求会生成新文件留到下一轮，不会丢也不会读到半截内容。
const (
	refreshFileName  = "mount-refresh.txt"
	refreshClaimName = "mount-refresh.claim"
)

var refreshMu sync.Mutex

// RequestRefresh 请求后台挂载进程丢弃指定连接的目录缓存。
// dataDir 是程序数据目录；remotePath 可以是连接名或带路径的远程路径。
// @param dataDir 程序数据目录
// @param remotePath 发生增删改的远程路径
// @return 写入请求文件失败时返回错误
func RequestRefresh(dataDir, remotePath string) error {
	name := strings.TrimSpace(config.RemoteName(remotePath))
	if strings.TrimSpace(dataDir) == "" || name == "" {
		return nil
	}
	refreshMu.Lock()
	defer refreshMu.Unlock()
	path := filepath.Join(dataDir, refreshFileName)
	names := map[string]bool{}
	// 累加已有请求：后台进程可能还没来得及取走上一次的请求。
	if data, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if value := strings.TrimSpace(line); value != "" {
				names[strings.ToLower(value)] = true
			}
		}
	}
	names[strings.ToLower(name)] = true
	var builder strings.Builder
	for value := range names {
		builder.WriteString(value + "\n")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(builder.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// TakeRefreshRequests 取走并清空当前全部刷新请求，返回其中的连接名；没有请求时返回 nil。
// @param dataDir 程序数据目录
// @return 待刷新的连接名列表
func TakeRefreshRequests(dataDir string) []string {
	path := filepath.Join(dataDir, refreshFileName)
	claim := filepath.Join(dataDir, refreshClaimName)
	// 认领：把请求文件改名；之后主界面再写入会生成新文件，留到下一轮处理。
	if err := os.Rename(path, claim); err != nil {
		return nil
	}
	data, err := os.ReadFile(claim)
	_ = os.Remove(claim)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var result []string
	for _, line := range strings.Split(string(data), "\n") {
		value := strings.TrimSpace(line)
		if value == "" || seen[strings.ToLower(value)] {
			continue
		}
		seen[strings.ToLower(value)] = true
		result = append(result, value)
	}
	return result
}
