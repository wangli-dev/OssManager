package download

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"OssManager/internal/config"
)

// Record 是一条传输记录，用于回看历史上传、下载与复制位置。
type Record struct {
	Time      string `json:"time"`
	Kind      string `json:"kind,omitempty"`
	Remote    string `json:"remote"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	LocalPath string `json:"localPath"`
	Size      int64  `json:"size"`
	Status    string `json:"status,omitempty"`
	Error     string `json:"error,omitempty"`
	Source    string `json:"source,omitempty"`
	Target    string `json:"target,omitempty"`
}

const maxRecords = 500

var mu sync.Mutex

func historyPath() string {
	return filepath.Join(config.StateDir(), "downloads.json")
}

func readLocked() []Record {
	data, err := os.ReadFile(historyPath())
	if err != nil {
		return nil
	}
	var records []Record
	if json.Unmarshal(data, &records) != nil {
		return nil
	}
	return records
}

func saveLocked(records []Record) {
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return
	}
	path := historyPath()
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// Read 读取下载记录，最新的在前。
func Read() []Record {
	mu.Lock()
	defer mu.Unlock()
	return readLocked()
}

// Add 追加一条下载记录。
func Add(remotePath, localPath string, size int64) {
	AddTask("download", remotePath, localPath, size, "done", "")
}

// AddTask 追加一条传输记录；kind 为 download/upload/copy 等，status 为 done/error。
func AddTask(kind, source, target string, size int64, status, errText string) {
	mu.Lock()
	defer mu.Unlock()
	if kind == "" {
		kind = "download"
	}
	records := readLocked()
	record := Record{
		Time:      time.Now().Format("2006-01-02 15:04:05"),
		Kind:      kind,
		Path:      source,
		LocalPath: target,
		Source:    source,
		Target:    target,
		Size:      size,
		Status:    status,
		Error:     errText,
	}
	if colon := strings.Index(source, ":"); colon > 0 {
		record.Remote = source[:colon]
	} else if kind == "upload" {
		// 上传的源是本地路径，连接位置取目标远程目录。
		record.Remote = target
	}
	record.Name = source
	if slash := strings.LastIndex(strings.ReplaceAll(source, "\\", "/"), "/"); slash >= 0 {
		record.Name = source[slash+1:]
	}
	records = append([]Record{record}, records...)
	if len(records) > maxRecords {
		records = records[:maxRecords]
	}
	saveLocked(records)
}

// RemoveByLocal 删除所有指向该本地路径的记录，返回删除条数。
func RemoveByLocal(localPath string) int {
	mu.Lock()
	defer mu.Unlock()
	records := readLocked()
	kept := make([]Record, 0, len(records))
	removed := 0
	for _, record := range records {
		if record.LocalPath == localPath {
			removed++
			continue
		}
		kept = append(kept, record)
	}
	if removed > 0 {
		saveLocked(kept)
	}
	return removed
}

// Clear 清空下载记录。
func Clear() error {
	mu.Lock()
	defer mu.Unlock()
	err := os.Remove(historyPath())
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
