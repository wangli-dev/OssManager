package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"OssManager/internal/rclonefs"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	rwalk "github.com/rclone/rclone/fs/walk"
)

// Task 是一个传输任务的实时状态，供传输中心展示进度、速度与结果。
type Task struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	Local     string `json:"localPath"`
	Source    string `json:"source"`
	Target    string `json:"target"`
	Direction string `json:"direction"`
	Total     int64  `json:"total"`
	Done      int64  `json:"done"`
	Speed     int64  `json:"speed"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	Started   string `json:"started"`
	Elapsed   int64  `json:"elapsedMs"`

	ctx       context.Context
	cancel    context.CancelFunc
	canceled  bool
	paused    bool
	lastTime  time.Time
	lastDone  int64
	startedAt time.Time
}

const maxFinishedTasks = 120

var (
	taskMu     sync.Mutex
	taskMap    = map[string]*Task{}
	taskOrder  []string
	taskSeq    int64
	finishHook func(Task)
	statePath  string
)

// persistedTask 是传输任务落盘结构，用于程序退出后恢复中断任务。
type persistedTask struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Source  string `json:"source"`
	Target  string `json:"target"`
	Total   int64  `json:"total"`
	Done    int64  `json:"done"`
	Status  string `json:"status"`
	Error   string `json:"error"`
	Started string `json:"started"`
}

// SetFinishHook 注册任务结束回调，用于写传输记录和发送系统通知。
func SetFinishHook(hook func(Task)) {
	taskMu.Lock()
	finishHook = hook
	taskMu.Unlock()
}

// NewTask 登记一个传输任务；kind 为 download/upload/copy/downloadDir/uploadDir/copyDir。
func NewTask(ctx context.Context, kind, name, source, target string) *Task {
	if ctx == nil {
		ctx = context.Background()
	}
	child, cancel := context.WithCancel(ctx)
	if name == "" {
		name = baseName(source)
	}
	task := &Task{
		ID:        "",
		Kind:      kind,
		Name:      name,
		Path:      source,
		Local:     target,
		Source:    source,
		Target:    target,
		Direction: directionOf(kind),
		Status:    "running",
		Started:   time.Now().Format("2006-01-02 15:04:05"),
		ctx:       child,
		cancel:    cancel,
		startedAt: time.Now(),
		lastTime:  time.Now(),
	}
	taskMu.Lock()
	taskSeq++
	task.ID = fmt.Sprintf("task-%d", taskSeq)
	taskMap[task.ID] = task
	taskOrder = append([]string{task.ID}, taskOrder...)
	// 只保留最近的已完成任务，正在运行的任务始终保留。
	if len(taskOrder) > maxFinishedTasks {
		kept := make([]string, 0, len(taskOrder))
		finished := 0
		for _, id := range taskOrder {
			value, ok := taskMap[id]
			if !ok {
				continue
			}
			if value.Status == "running" || value.Status == "canceling" {
				kept = append(kept, id)
				continue
			}
			if finished < maxFinishedTasks {
				kept = append(kept, id)
				finished++
				continue
			}
			delete(taskMap, id)
		}
		taskOrder = kept
	}
	taskMu.Unlock()
	persistTasks()
	return task
}

// SetStatePath 设置传输任务状态文件路径；空路径表示不持久化。
func SetStatePath(path string) {
	taskMu.Lock()
	statePath = path
	taskMu.Unlock()
}

// LoadState 读取上次退出时的任务；运行中的任务标记为已中断，便于用户手动重试。
func LoadState(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			SetStatePath(path)
			return nil
		}
		return err
	}
	var saved []persistedTask
	if err := json.Unmarshal(data, &saved); err != nil {
		SetStatePath(path)
		return err
	}
	taskMu.Lock()
	statePath = path
	for _, item := range saved {
		if _, exists := taskMap[item.ID]; exists || item.Kind == "" || item.Source == "" {
			continue
		}
		if strings.HasPrefix(item.ID, "task-") {
			var seq int64
			if _, err := fmt.Sscanf(item.ID, "task-%d", &seq); err == nil && seq > taskSeq {
				taskSeq = seq
			}
		}
		status := item.Status
		errText := item.Error
		if status == "running" || status == "canceling" || status == "" {
			status = "interrupted"
			errText = "上次退出时传输中断"
		}
		task := &Task{
			ID:        item.ID,
			Kind:      item.Kind,
			Name:      item.Name,
			Path:      item.Source,
			Local:     item.Target,
			Source:    item.Source,
			Target:    item.Target,
			Direction: directionOf(item.Kind),
			Total:     item.Total,
			Done:      item.Done,
			Status:    status,
			Error:     errText,
			Started:   item.Started,
			ctx:       context.Background(),
		}
		taskMap[task.ID] = task
		taskOrder = append(taskOrder, task.ID)
	}
	taskMu.Unlock()
	return nil
}

// persistTasks 把未完成任务写入状态文件；已完成任务由历史记录保存。
func persistTasks() {
	taskMu.Lock()
	path := statePath
	if path == "" {
		taskMu.Unlock()
		return
	}
	items := make([]persistedTask, 0, len(taskOrder))
	for _, id := range taskOrder {
		task, ok := taskMap[id]
		if !ok {
			continue
		}
		if task.Status == "done" || task.Status == "canceled" {
			continue
		}
		items = append(items, persistedTask{
			ID: task.ID, Kind: task.Kind, Name: task.Name,
			Source: task.Source, Target: task.Target,
			Total: task.Total, Done: task.Done,
			Status: task.Status, Error: task.Error, Started: task.Started,
		})
	}
	taskMu.Unlock()
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

func directionOf(kind string) string {
	switch {
	case strings.Contains(kind, "upload"):
		return "up"
	case strings.Contains(kind, "download"):
		return "down"
	default:
		return "remote"
	}
}

func baseName(path string) string {
	value := strings.TrimRight(strings.ReplaceAll(path, "\\", "/"), "/")
	if index := strings.LastIndex(value, "/"); index >= 0 {
		return value[index+1:]
	}
	return value
}

// Context 返回任务上下文，取消任务时子操作会尽快退出。
func (t *Task) Context() context.Context {
	if t == nil || t.ctx == nil {
		return context.Background()
	}
	return t.ctx
}

// SetTotal 记录对象总大小。
func (t *Task) SetTotal(size int64) {
	taskMu.Lock()
	t.Total = size
	taskMu.Unlock()
}

// SetDone 设置已传输字节，用于断点续传恢复进度。
func (t *Task) SetDone(size int64) {
	taskMu.Lock()
	t.Done = size
	t.lastDone = size
	t.lastTime = time.Now()
	taskMu.Unlock()
}

// AddTotal 增加总大小，用于目录传输边统计边更新。
func (t *Task) AddTotal(size int64) {
	taskMu.Lock()
	t.Total += size
	taskMu.Unlock()
}

// AddBytes 累加已传输字节并计算瞬时速度。
func (t *Task) AddBytes(count int64) int64 {
	if t == nil || count <= 0 {
		return 0
	}
	down := t.Direction == "down"
	if down {
		downBytes.Add(count)
	}
	taskMu.Lock()
	defer taskMu.Unlock()
	t.Done += count
	now := time.Now()
	if elapsed := now.Sub(t.lastTime); elapsed >= 400*time.Millisecond {
		t.Speed = int64(float64(t.Done-t.lastDone) / elapsed.Seconds())
		t.lastTime, t.lastDone = now, t.Done
	}
	return t.Done
}

// SetSpeed 更新瞬时速度（字节/秒）。
func (t *Task) SetSpeed(speed float64) {
	taskMu.Lock()
	t.Speed = int64(speed)
	taskMu.Unlock()
}

// DoneBytes 读取已传输字节（线程安全）。
func (t *Task) DoneBytes() int64 {
	taskMu.Lock()
	defer taskMu.Unlock()
	return t.Done
}

// Restart 把任务恢复到刚开始的状态，用于分片失败后改走单流重试。
func (t *Task) Restart() {
	taskMu.Lock()
	defer taskMu.Unlock()
	t.Done = 0
	t.Speed = 0
	t.Status = "running"
	t.Error = ""
	t.lastTime = time.Now()
	t.lastDone = 0
}

// Cancel 请求取消任务；实际状态在操作返回后由 Finish 标记。
func (t *Task) Cancel() {
	taskMu.Lock()
	if t.Status == "running" {
		t.canceled = true
		t.Status = "canceling"
	}
	cancel := t.cancel
	taskMu.Unlock()
	if cancel != nil {
		cancel()
	}
	persistTasks()
}

// Pause 请求暂停任务并保留已下载的部分文件，稍后可继续。
func (t *Task) Pause() {
	taskMu.Lock()
	if t.Status == "running" {
		t.paused = true
		t.Status = "paused"
	}
	cancel := t.cancel
	taskMu.Unlock()
	if cancel != nil {
		cancel()
	}
	persistTasks()
}

// PauseTask 按 ID 暂停任务。
func PauseTask(id string) bool {
	taskMu.Lock()
	task, ok := taskMap[id]
	taskMu.Unlock()
	if !ok {
		return false
	}
	task.Pause()
	return true
}

// Finish 标记任务完成、失败或取消，并触发结束回调。
func (t *Task) Finish(err error) {
	taskMu.Lock()
	if t.Status == "done" || t.Status == "error" || t.Status == "canceled" {
		taskMu.Unlock()
		return
	}
	if err == nil {
		t.Status = "done"
		if t.Total > 0 {
			t.Done = t.Total
		}
	} else if t.paused {
		t.Status = "paused"
		t.Error = ""
	} else if t.canceled || errors.Is(err, context.Canceled) {
		t.Status = "canceled"
		t.Error = "已取消"
	} else {
		t.Status = "error"
		t.Error = err.Error()
	}
	t.Speed = 0
	t.Elapsed = time.Since(t.startedAt).Milliseconds()
	if t.cancel != nil {
		t.cancel()
	}
	snapshot := snapshotLocked(t)
	hook := finishHook
	taskMu.Unlock()
	if hook != nil {
		hook(snapshot)
	}
	persistTasks()
}

// ListTasks 返回全部传输任务的快照，最新的在前。
func ListTasks() []Task {
	taskMu.Lock()
	defer taskMu.Unlock()
	result := make([]Task, 0, len(taskOrder))
	for _, id := range taskOrder {
		task, ok := taskMap[id]
		if !ok {
			continue
		}
		result = append(result, snapshotLocked(task))
	}
	return result
}

func snapshotLocked(task *Task) Task {
	snapshot := *task
	snapshot.ctx = nil
	snapshot.cancel = nil
	if snapshot.Status == "running" || snapshot.Status == "canceling" {
		snapshot.Elapsed = time.Since(task.startedAt).Milliseconds()
	}
	return snapshot
}

// CancelTask 按 ID 取消正在运行的任务。
func CancelTask(id string) bool {
	taskMu.Lock()
	task, ok := taskMap[id]
	taskMu.Unlock()
	if !ok {
		return false
	}
	task.Cancel()
	return true
}

// TaskByID 返回指定任务的快照，用于重试时还原操作参数。
func TaskByID(id string) (Task, bool) {
	taskMu.Lock()
	defer taskMu.Unlock()
	task, ok := taskMap[id]
	if !ok {
		return Task{}, false
	}
	return snapshotLocked(task), true
}

// RunningTask 查找未结束（运行、暂停或取消中）且源、目标都与给定值相同的任务。
// 用于避免同一个文件被重复排队：源按本地路径规则忽略大小写，目标区分大小写。
// @param source 任务来源，上传时是本地文件或目录
// @param target 任务目标，上传时是远程目录
// @return 命中的任务快照与是否找到
func RunningTask(source, target string) (Task, bool) {
	taskMu.Lock()
	defer taskMu.Unlock()
	for _, id := range taskOrder {
		task, ok := taskMap[id]
		if !ok {
			continue
		}
		if task.Status != "running" && task.Status != "canceling" && task.Status != "paused" {
			continue
		}
		if task.Target == target && strings.EqualFold(filepath.Clean(task.Source), filepath.Clean(source)) {
			return snapshotLocked(task), true
		}
	}
	return Task{}, false
}

// ClearFinishedTasks 清除已完成、失败与已取消的任务，保留正在运行的。
func ClearFinishedTasks() {
	taskMu.Lock()
	var kept []string
	for _, id := range taskOrder {
		if task, ok := taskMap[id]; ok && (task.Status == "running" || task.Status == "canceling") {
			kept = append(kept, id)
			continue
		}
		delete(taskMap, id)
	}
	taskOrder = kept
	taskMu.Unlock()
	persistTasks()
}

// RemoveTask 删除一个任务及其持久化记录，用于重试后清理旧的中断任务。
func RemoveTask(id string) {
	taskMu.Lock()
	if _, ok := taskMap[id]; !ok {
		taskMu.Unlock()
		return
	}
	delete(taskMap, id)
	for index, item := range taskOrder {
		if item == id {
			taskOrder = append(taskOrder[:index], taskOrder[index+1:]...)
			break
		}
	}
	taskMu.Unlock()
	persistTasks()
}

// multiThreadCutoff 小于该大小的文件不分片：小文件多开连接反而更慢。
const multiThreadCutoff = 8 << 20

// DownloadWithProgress 下载单个对象并登记传输任务，速度按 400 毫秒窗口计算。
// streams 大于 1 且文件足够大时按字节区间并行下载，以更充分地利用带宽。
func DownloadWithProgress(ctx context.Context, confPath, remotePath, localDir string, streams int) (string, error) {
	task := NewTask(ctx, "download", baseName(remotePath), remotePath, filepath.Join(localDir, baseName(remotePath)))
	return DownloadTask(task, confPath, remotePath, localDir, streams)
}

// DownloadTask 在已登记的任务上执行下载，供传输中心取消与查看进度。
func DownloadTask(task *Task, confPath, remotePath, localDir string, streams int) (string, error) {
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return "", err
	}
	if err := task.Context().Err(); err != nil {
		task.Finish(err)
		return "", err
	}
	parent, name := splitRemote(remotePath)
	if name == "" {
		err := os.ErrInvalid
		task.Finish(err)
		return "", err
	}
	srcFs, err := rclonefs.NewFs(task.Context(), confPath, parent)
	if err != nil {
		task.Finish(err)
		return "", err
	}
	srcObj, err := srcFs.NewObject(task.Context(), name)
	if err != nil {
		task.Finish(err)
		return "", err
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		task.Finish(err)
		return "", err
	}
	target := filepath.Join(localDir, name)
	size := srcObj.Size()
	task.SetTotal(size)

	if streams > 1 && size >= multiThreadCutoff {
		if err := downloadParallel(task, srcObj, target, size, streams); err == nil {
			if modTime := srcObj.ModTime(task.Context()); !modTime.IsZero() {
				_ = os.Chtimes(target, modTime, modTime)
			}
			task.Finish(nil)
			return target, nil
		}
		// 分片失败（例如服务端不支持范围请求）时删除半成品，退回单流重试。
		_ = os.Remove(target)
		if task.Context().Err() != nil {
			task.Finish(task.Context().Err())
			return "", task.Context().Err()
		}
		task.Restart()
	}

	reader, err := srcObj.Open(task.Context())
	if err != nil {
		task.Finish(err)
		return "", err
	}
	defer reader.Close()

	writer, err := os.Create(target)
	if err != nil {
		task.Finish(err)
		return "", err
	}

	buffer := make([]byte, 1<<20)
	for {
		if err := task.Context().Err(); err != nil {
			writer.Close()
			task.Finish(err)
			return "", err
		}
		count, readErr := reader.Read(buffer)
		if count > 0 {
			if _, writeErr := writer.Write(buffer[:count]); writeErr != nil {
				writer.Close()
				task.Finish(writeErr)
				return "", writeErr
			}
			task.AddBytes(int64(count))
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			writer.Close()
			task.Finish(readErr)
			return "", readErr
		}
	}
	if err := writer.Close(); err != nil {
		task.Finish(err)
		return "", err
	}
	if modTime := srcObj.ModTime(task.Context()); !modTime.IsZero() {
		_ = os.Chtimes(target, modTime, modTime)
	}
	task.Finish(nil)
	return target, nil
}

// DownloadResume 从本地部分文件继续下载；不支持续传时自动退回完整下载。
func DownloadResume(ctx context.Context, confPath, remotePath, localPath string, streams int) error {
	task := NewTask(ctx, "download", baseName(remotePath), remotePath, localPath)
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return err
	}
	parent, name := splitRemote(remotePath)
	if name == "" {
		err := os.ErrInvalid
		task.Finish(err)
		return err
	}
	srcFs, err := rclonefs.NewFs(task.Context(), confPath, parent)
	if err != nil {
		task.Finish(err)
		return err
	}
	srcObj, err := srcFs.NewObject(task.Context(), name)
	if err != nil {
		task.Finish(err)
		return err
	}
	size := srcObj.Size()
	offset := int64(0)
	if info, statErr := os.Stat(localPath); statErr == nil && info.Size() > 0 && info.Size() < size {
		offset = info.Size()
	}
	if size > 0 && offset >= size {
		task.Finish(nil)
		return nil
	}
	if offset <= 0 {
		_, err := DownloadTask(task, confPath, remotePath, filepath.Dir(localPath), streams)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		task.Finish(err)
		return err
	}
	reader, err := srcObj.Open(task.Context(), &fs.RangeOption{Start: offset, End: size - 1})
	if err != nil {
		task.Finish(err)
		return err
	}
	defer reader.Close()
	writer, err := os.OpenFile(localPath, os.O_WRONLY, 0o644)
	if err != nil {
		task.Finish(err)
		return err
	}
	if _, err := writer.Seek(offset, io.SeekStart); err != nil {
		writer.Close()
		task.Finish(err)
		return err
	}
	task.SetTotal(size)
	task.SetDone(offset)
	buffer := make([]byte, 1<<20)
	for {
		if err := task.Context().Err(); err != nil {
			writer.Close()
			task.Finish(err)
			return err
		}
		count, readErr := reader.Read(buffer)
		if count > 0 {
			if _, writeErr := writer.Write(buffer[:count]); writeErr != nil {
				writer.Close()
				task.Finish(writeErr)
				return writeErr
			}
			task.AddBytes(int64(count))
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			writer.Close()
			task.Finish(readErr)
			return readErr
		}
	}
	if err := writer.Close(); err != nil {
		task.Finish(err)
		return err
	}
	task.Finish(nil)
	return nil
}

// downloadParallel 把对象按字节区间切给多个 goroutine 并行写入同一文件。
func downloadParallel(task *Task, src fs.Object, target string, size int64, streams int) error {
	if streams > int(size) {
		streams = int(size)
	}
	if streams < 1 {
		return os.ErrInvalid
	}
	file, err := os.Create(target)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Truncate(size); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(task.Context())
	defer cancel()

	chunk := (size + int64(streams) - 1) / int64(streams)
	errCh := make(chan error, streams)
	var wg sync.WaitGroup
	for index := 0; index < streams; index++ {
		start := int64(index) * chunk
		if start >= size {
			break
		}
		end := start + chunk - 1
		if end >= size {
			end = size - 1
		}
		wg.Add(1)
		go func(start, end int64) {
			defer wg.Done()
			if err := downloadRange(ctx, src, file, start, end, task); err != nil {
				select {
				case errCh <- err:
				default:
				}
				cancel()
			}
		}(start, end)
	}
	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
		return ctx.Err()
	}
}

// downloadRange 读取 [start, end] 区间并写入本地文件的对应偏移。
func downloadRange(ctx context.Context, src fs.Object, file *os.File, start, end int64, task *Task) error {
	reader, err := src.Open(ctx, &fs.RangeOption{Start: start, End: end})
	if err != nil {
		return err
	}
	defer reader.Close()
	want := end - start + 1
	buffer := make([]byte, 1<<20)
	var offset int64
	for offset < want {
		if err := ctx.Err(); err != nil {
			return err
		}
		limit := int64(len(buffer))
		if remaining := want - offset; remaining < limit {
			limit = remaining
		}
		count, readErr := reader.Read(buffer[:limit])
		if count > 0 {
			if _, writeErr := file.WriteAt(buffer[:count], start+offset); writeErr != nil {
				return writeErr
			}
			offset += int64(count)
			task.AddBytes(int64(count))
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if offset != want {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// taskObject 包装远程对象，在读取时累计任务进度与全局上传速度。
type taskObject struct {
	fs.Object
	task    *Task
	counter *atomic.Int64
}

func (o taskObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	reader, err := o.Object.Open(ctx, options...)
	if err != nil {
		return nil, err
	}
	return &taskReader{ReadCloser: reader, task: o.task, counter: o.counter}, nil
}

type taskReader struct {
	io.ReadCloser
	task    *Task
	counter *atomic.Int64
}

func (r *taskReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		if r.counter != nil {
			r.counter.Add(int64(n))
		}
		r.task.AddBytes(int64(n))
	}
	return n, err
}

// DownloadFolder 递归下载远程目录到本地目录，并登记目录传输任务。
func DownloadFolder(ctx context.Context, confPath, remoteDir, localDir string) error {
	task := NewTask(ctx, "downloadDir", baseName(remoteDir), remoteDir, localDir)
	return DownloadFolderTask(task, confPath, remoteDir, localDir)
}

// DownloadFolderTask 在已登记的任务上递归下载目录。
func DownloadFolderTask(task *Task, confPath, remoteDir, localDir string) error {
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return err
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		task.Finish(err)
		return err
	}
	srcFs, err := rclonefs.NewFs(task.Context(), confPath, remoteDir)
	if err != nil {
		task.Finish(err)
		return err
	}
	err = rwalk.Walk(task.Context(), srcFs, "", false, -1, func(path string, entries fs.DirEntries, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		for _, entry := range entries {
			obj, ok := entry.(fs.Object)
			if !ok {
				continue
			}
			if err := task.Context().Err(); err != nil {
				return err
			}
			relative := obj.Remote()
			target := localDir
			if dir := filepath.Dir(relative); dir != "." {
				target = filepath.Join(localDir, dir)
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			dstFs, err := fs.NewFs(task.Context(), target)
			if err != nil {
				return err
			}
			wrapped := taskObject{Object: obj, task: task}
			if _, err := operations.Copy(task.Context(), dstFs, nil, filepath.Base(relative), wrapped); err != nil {
				return err
			}
		}
		return nil
	})
	task.Finish(err)
	return err
}

// WaitForTask 等待任务结束，主要用于需要同步结果的批量操作。
func WaitForTask(task *Task) {
	if task == nil {
		return
	}
	for {
		taskMu.Lock()
		status := task.Status
		taskMu.Unlock()
		if status != "running" && status != "canceling" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
