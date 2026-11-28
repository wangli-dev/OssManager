// Package notify 发送 Windows 系统通知；失败时静默，不影响主流程。
package notify

import (
	"sync"

	"git.sr.ht/~jackmordaunt/go-toast/v2"
)

var mu sync.Mutex

// Show 发送一条 Windows 通知。
func Show(title, body string) {
	mu.Lock()
	defer mu.Unlock()
	notification := toast.Notification{
		AppID: "OssManager",
		Title: title,
		Body:  body,
	}
	_ = notification.Push()
}
