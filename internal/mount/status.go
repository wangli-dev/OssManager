package mount

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"OssManager/internal/config"
)

// Status 是一条后台挂载状态，供主界面展示失败原因。
type Status struct {
	Drive   string `json:"drive"`
	Remote  string `json:"remote"`
	Volume  string `json:"volume"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
	Updated string `json:"updated"`
}

func statusPath() string {
	return filepath.Join(config.StateDir(), "mount-status.json")
}

// WriteStatus 原子写入后台挂载状态。
func WriteStatus(items []Status) {
	if items == nil {
		items = []Status{}
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return
	}
	path := statusPath()
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// ReadStatus 读取后台挂载状态。
func ReadStatus() []Status {
	data, err := os.ReadFile(statusPath())
	if err != nil {
		return nil
	}
	var items []Status
	if json.Unmarshal(data, &items) != nil {
		return nil
	}
	return items
}

// NewStatus 构造一条状态并填充更新时间。
func NewStatus(drive, remote, volume, state, errText string) Status {
	return Status{
		Drive:   drive,
		Remote:  remote,
		Volume:  volume,
		State:   state,
		Error:   errText,
		Updated: time.Now().Format("2006-01-02 15:04:05"),
	}
}
