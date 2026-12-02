package mount

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
)

// vfsCacheIdle 匹配缓存清理线程每分钟输出的统计行：没有文件被占用、没有待上传或上传中的任务，
// 分组依次是文件数的新值与旧值、占用大小的新值与旧值。
var vfsCacheIdle = regexp.MustCompile(`^vfs cache: cleaned: objects (\d+) \(was (\d+)\) in use 0, to upload 0, uploading 0, total size (\S+) \(was (\S+)\)$`)

// QuietLogHandler 包住 rclone 的日志处理器，丢弃挂载场景下已知无害的日志行，其余原样交给 next。
// 丢弃的有三类：缓存清理线程每分钟一次的空闲统计（每个盘符每天上千行且内容相同）、每次挂载各出现一次的
// 「远端不支持变更轮询」与 WinFsp 探测符号链接支持产生的报错、系统组件在盘符根新建目录时因名称不符合
// 对象存储桶命名规则被拒绝的报错。上传失败、目录读取失败等真正的读写错误不受影响。
func QuietLogHandler(next slog.Handler) slog.Handler {
	return quietHandler{next: next}
}

// quietHandler 是 rclone 日志处理器的包装，只负责在转发前丢弃已知无害的日志行。
type quietHandler struct{ next slog.Handler }

func (h quietHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h quietHandler) Handle(ctx context.Context, record slog.Record) error {
	if isLogNoise(record.Message) {
		return nil
	}
	return h.next.Handle(ctx, record)
}

func (h quietHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return quietHandler{next: h.next.WithAttrs(attrs)}
}

func (h quietHandler) WithGroup(name string) slog.Handler {
	return quietHandler{next: h.next.WithGroup(name)}
}

// isLogNoise 按消息原文判断是否为已知无害的日志行；rclone 改了措辞后只是不再过滤，不影响功能。
func isLogNoise(message string) bool {
	if strings.HasPrefix(message, "vfs cache: cleaned: ") {
		counts := vfsCacheIdle.FindStringSubmatch(message)
		return counts != nil && counts[1] == counts[2] && counts[3] == counts[4]
	}
	if message == "poll-interval is not supported by this remote" ||
		message == "symlinks not supported without the --links flag: /" {
		return true
	}
	// 盘符根下新建目录等于新建桶，名称不合法时对象存储返回 InvalidBucketName。
	return strings.Contains(message, "CreateBucket") && strings.Contains(message, "InvalidBucketName")
}
