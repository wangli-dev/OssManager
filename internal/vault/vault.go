// Package vault 负责连接配置的加密保存与主密码解锁。
//
// 连接配置使用 rclone 兼容的 RCLONE_ENCRYPT_V0 格式加密；解锁后把配置密码
// 交给 rclone 内核，因此浏览、挂载、传输都不需要明文配置文件。
// 未启用主密码时，配置密码由 Windows DPAPI 保护，当前用户登录后可自动解锁；
// 启用主密码后，配置密码由主密码派生的密钥保护，必须手动解锁。
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	rcloneconfig "github.com/rclone/rclone/fs/config"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/pbkdf2"
	"golang.org/x/sys/windows"
)

const (
	vaultVersion   = 1
	modeDPAPI      = "dpapi"
	modePassword   = "password"
	configHeader   = "RCLONE_ENCRYPT_V0:"
	passwordRounds = 210000
)

// ErrLocked 表示已启用主密码但尚未解锁，凭据不可用。
var ErrLocked = errors.New("凭据已锁定，请先输入主密码")

// Status 是凭据加密状态，供界面决定是否弹出解锁框。
type Status struct {
	PasswordEnabled bool   `json:"passwordEnabled"`
	Unlocked        bool   `json:"unlocked"`
	Mode            string `json:"mode"`
}

type vaultFile struct {
	Version int    `json:"version"`
	Mode    string `json:"mode"`
	Salt    string `json:"salt,omitempty"`
	Wrapped string `json:"wrapped"`
}

var (
	mu          sync.RWMutex
	vaultPath   string
	sessionPath string
	mode        string
	salt        []byte
	wrapped     []byte
	password    string
	unlocked    bool
)

// Init 读取或创建凭据文件；返回 nil 表示初始化完成，未解锁时状态中 Unlocked 为 false。
// dir 是程序数据目录。
func Init(dir string) error {
	mu.Lock()
	defer mu.Unlock()
	vaultPath = filepath.Join(dir, "vault.json")
	sessionPath = filepath.Join(dir, "vault.session")
	unlocked = false
	password = ""

	data, err := os.ReadFile(vaultPath)
	if errors.Is(err, os.ErrNotExist) {
		return createLockedFreeVault()
	}
	if err != nil {
		return fmt.Errorf("读取凭据文件失败：%w", err)
	}
	var file vaultFile
	if err := json.Unmarshal(data, &file); err != nil || file.Version != vaultVersion {
		return errors.New("凭据文件格式不正确")
	}
	if file.Mode != modeDPAPI && file.Mode != modePassword {
		return fmt.Errorf("不支持的凭据保护方式：%s", file.Mode)
	}
	mode = file.Mode
	wrapped, err = base64.StdEncoding.DecodeString(file.Wrapped)
	if err != nil {
		return errors.New("凭据文件已损坏")
	}
	if file.Salt != "" {
		salt, err = base64.StdEncoding.DecodeString(file.Salt)
		if err != nil {
			return errors.New("凭据文件已损坏")
		}
	} else {
		salt = nil
	}
	if mode == modeDPAPI {
		secret, err := unprotect(wrapped)
		if err != nil {
			return fmt.Errorf("自动解密凭据失败：%w", err)
		}
		activateLocked(string(secret))
		return nil
	}
	// 主密码模式：尝试使用上次解锁留下的会话文件，让后台挂载进程继续工作。
	if trySessionLocked() {
		return nil
	}
	return nil
}

// createLockedFreeVault 首次运行时生成随机配置密码并用 DPAPI 保护，主密码默认关闭。
func createLockedFreeVault() error {
	secret, err := randomPassword()
	if err != nil {
		return err
	}
	protected, err := protect([]byte(secret))
	if err != nil {
		return fmt.Errorf("Windows 凭据保护不可用：%w", err)
	}
	mode = modeDPAPI
	wrapped = protected
	salt = nil
	unlocked = true
	password = secret
	setRclonePassword(secret)
	return saveFileLocked()
}

// activateLocked 在持有锁的情况下激活配置密码。
func activateLocked(secret string) {
	unlocked = true
	password = secret
	setRclonePassword(secret)
}

// setRclonePassword 让 rclone 内核使用同一配置密码读取加密文件。
func setRclonePassword(secret string) {
	_ = os.Setenv("RCLONE_CONFIG_PASS", secret)
	_ = rcloneconfig.SetConfigPassword(secret)
}

// clearRclonePassword 在锁定或退出时清理进程内配置密码。
func clearRclonePassword() {
	_ = os.Unsetenv("RCLONE_CONFIG_PASS")
	rcloneconfig.ClearConfigPassword()
}

// CurrentStatus 返回当前凭据状态。
func CurrentStatus() Status {
	mu.RLock()
	defer mu.RUnlock()
	return Status{PasswordEnabled: mode == modePassword, Unlocked: unlocked, Mode: mode}
}

// Unlocked 返回是否已解锁。
func Unlocked() bool {
	mu.RLock()
	defer mu.RUnlock()
	return unlocked
}

// PasswordEnabled 返回是否启用了主密码。
func PasswordEnabled() bool {
	mu.RLock()
	defer mu.RUnlock()
	return mode == modePassword
}

// Unlock 用主密码解锁凭据；未启用主密码时无需调用。
func Unlock(input string) error {
	mu.Lock()
	defer mu.Unlock()
	if unlocked {
		return nil
	}
	if mode != modePassword {
		return errors.New("当前没有启用主密码")
	}
	secret, err := unwrapPasswordLocked(input)
	if err != nil {
		return err
	}
	activateLocked(secret)
	_ = writeSessionLocked(secret)
	return nil
}

// Lock 立即锁定凭据；仅主密码模式下有效，后台挂载会话文件保留。
func Lock() error {
	mu.Lock()
	defer mu.Unlock()
	if mode != modePassword {
		return errors.New("当前没有启用主密码")
	}
	if !unlocked {
		return nil
	}
	unlocked = false
	password = ""
	clearRclonePassword()
	return nil
}

// EnablePassword 启用主密码；调用前必须已解锁。
func EnablePassword(input string) error {
	if len(input) < 6 {
		return errors.New("主密码至少 6 位")
	}
	mu.Lock()
	defer mu.Unlock()
	if !unlocked {
		return ErrLocked
	}
	newSalt := make([]byte, 16)
	if _, err := rand.Read(newSalt); err != nil {
		return err
	}
	key := deriveKey(input, newSalt)
	box, err := wrapKey(key, []byte(password))
	if err != nil {
		return err
	}
	mode = modePassword
	salt = newSalt
	wrapped = box
	if err := saveFileLocked(); err != nil {
		return err
	}
	return writeSessionLocked(password)
}

// DisablePassword 关闭主密码；必须提供当前主密码进行确认。
func DisablePassword(input string) error {
	mu.Lock()
	defer mu.Unlock()
	if mode != modePassword {
		return nil
	}
	secret, err := unwrapPasswordLocked(input)
	if err != nil {
		return err
	}
	protected, err := protect([]byte(secret))
	if err != nil {
		return fmt.Errorf("Windows 凭据保护不可用：%w", err)
	}
	mode = modeDPAPI
	salt = nil
	wrapped = protected
	unlocked = true
	password = secret
	setRclonePassword(secret)
	if err := saveFileLocked(); err != nil {
		return err
	}
	_ = os.Remove(sessionPath)
	return nil
}

// ChangePassword 修改主密码；旧密码校验失败时不会改动任何内容。
func ChangePassword(oldInput, newInput string) error {
	if len(newInput) < 6 {
		return errors.New("新主密码至少 6 位")
	}
	mu.Lock()
	defer mu.Unlock()
	if mode != modePassword {
		return errors.New("当前没有启用主密码")
	}
	if _, err := unwrapPasswordLocked(oldInput); err != nil {
		return err
	}
	if !unlocked {
		return ErrLocked
	}
	newSalt := make([]byte, 16)
	if _, err := rand.Read(newSalt); err != nil {
		return err
	}
	key := deriveKey(newInput, newSalt)
	box, err := wrapKey(key, []byte(password))
	if err != nil {
		return err
	}
	salt = newSalt
	wrapped = box
	if err := saveFileLocked(); err != nil {
		return err
	}
	return writeSessionLocked(password)
}

// unwrapPasswordLocked 校验并解出 rclone 配置密码。
func unwrapPasswordLocked(input string) (string, error) {
	if mode != modePassword {
		return "", errors.New("当前没有启用主密码")
	}
	key := deriveKey(input, salt)
	secret, err := unwrapKey(key, wrapped)
	if err != nil {
		return "", errors.New("主密码不正确")
	}
	return string(secret), nil
}

// EnsureConfigEncrypted 把仍是明文的连接配置转换为加密格式；已是密文时直接返回。
func EnsureConfigEncrypted(path string) error {
	mu.Lock()
	defer mu.Unlock()
	if !unlocked {
		return ErrLocked
	}
	if strings.TrimSpace(path) == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if isEncrypted(data) {
		return nil
	}
	sealed, err := sealLocked(data)
	if err != nil {
		return err
	}
	return writeAtomic(path, sealed)
}

// ReadFile 读取并解密连接配置；未加密的旧文件按明文返回。
func ReadFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return OpenConfig(data)
}

// WriteFileAtomic 加密后原子写入连接配置。
func WriteFileAtomic(path string, data []byte) error {
	sealed, err := SealConfig(data)
	if err != nil {
		return err
	}
	return writeAtomic(path, sealed)
}

// SealConfig 把明文配置转换为 rclone 兼容的加密格式。
func SealConfig(data []byte) ([]byte, error) {
	mu.Lock()
	defer mu.Unlock()
	return sealLocked(data)
}

// OpenConfig 解密 rclone 加密配置；明文配置原样返回。
func OpenConfig(data []byte) ([]byte, error) {
	mu.RLock()
	defer mu.RUnlock()
	if !unlocked && mode == modePassword {
		return nil, ErrLocked
	}
	if !isEncrypted(data) {
		return data, nil
	}
	if !unlocked {
		return nil, ErrLocked
	}
	text := string(data)
	index := strings.Index(text, configHeader)
	if index < 0 {
		return nil, errors.New("无法识别的加密配置")
	}
	encoded := strings.TrimSpace(text[index+len(configHeader):])
	box, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("配置解密失败：%w", err)
	}
	if len(box) < 24+secretbox.Overhead {
		return nil, errors.New("加密配置数据不完整")
	}
	var nonce [24]byte
	copy(nonce[:], box[:24])
	var key [32]byte
	copy(key[:], configKeyLocked())
	out, ok := secretbox.Open(nil, box[24:], &nonce, &key)
	if !ok {
		return nil, errors.New("配置解密失败：配置密码不正确")
	}
	return out, nil
}

// sealLocked 在持有锁的情况下加密配置文本。
func sealLocked(data []byte) ([]byte, error) {
	if !unlocked {
		return nil, ErrLocked
	}
	if isEncrypted(data) {
		return data, nil
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	var key [32]byte
	copy(key[:], configKeyLocked())
	box := secretbox.Seal(nil, data, &nonce, &key)
	encoded := base64.StdEncoding.EncodeToString(append(nonce[:], box...))
	var builder strings.Builder
	builder.WriteString("# Encrypted rclone configuration File\n\n")
	builder.WriteString(configHeader)
	builder.WriteString("\n")
	builder.WriteString(encoded)
	builder.WriteString("\n")
	return []byte(builder.String()), nil
}

// configKeyLocked 按 rclone 的规则由配置密码派生 32 字节密钥。
func configKeyLocked() []byte {
	sum := sha256.Sum256([]byte("[" + password + "][rclone-config]"))
	return sum[:]
}

func isEncrypted(data []byte) bool {
	return strings.Contains(string(data), configHeader)
}

// SaveSession 把配置密码用 DPAPI 保护后写入会话文件，供后台挂载进程读取。
func SaveSession() error {
	mu.Lock()
	defer mu.Unlock()
	if !unlocked || mode != modePassword {
		return nil
	}
	return writeSessionLocked(password)
}

// TrySession 尝试读取会话文件恢复解锁状态；成功返回 true。
func TrySession() bool {
	mu.Lock()
	defer mu.Unlock()
	if unlocked {
		return true
	}
	return trySessionLocked()
}

func trySessionLocked() bool {
	data, err := os.ReadFile(sessionPath)
	if err != nil {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil {
		return false
	}
	secret, err := unprotect(raw)
	if err != nil {
		return false
	}
	activateLocked(string(secret))
	return true
}

// ClearSession 删除会话文件；主程序退出时调用，避免主密码被后台进程长期绕过。
func ClearSession() {
	mu.RLock()
	path := sessionPath
	mu.RUnlock()
	if path != "" {
		_ = os.Remove(path)
	}
}

// writeSessionLocked 写入 DPAPI 保护的配置密码。
func writeSessionLocked(secret string) error {
	protected, err := protect([]byte(secret))
	if err != nil {
		return err
	}
	if err := os.WriteFile(sessionPath, []byte(base64.StdEncoding.EncodeToString(protected)), 0o600); err != nil {
		return err
	}
	return nil
}

// saveFileLocked 保存凭据文件。
func saveFileLocked() error {
	file := vaultFile{
		Version: vaultVersion,
		Mode:    mode,
		Salt:    base64.StdEncoding.EncodeToString(salt),
		Wrapped: base64.StdEncoding.EncodeToString(wrapped),
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(vaultPath, data)
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func randomPassword() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

func deriveKey(password string, salt []byte) []byte {
	return pbkdf2.Key([]byte(password), salt, passwordRounds, 32, sha256.New)
}

func wrapKey(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, data, nil), nil
}

func unwrapKey(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(data) < gcm.NonceSize() {
		return nil, errors.New("凭据数据不完整")
	}
	return gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], nil)
}

// protect 使用当前 Windows 用户的 DPAPI 加密数据。
func protect(data []byte) ([]byte, error) {
	var in windows.DataBlob
	if len(data) > 0 {
		in.Size = uint32(len(data))
		in.Data = &data[0]
	}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) //nolint:errcheck
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}

// unprotect 使用当前 Windows 用户的 DPAPI 解密数据。
func unprotect(data []byte) ([]byte, error) {
	var in windows.DataBlob
	if len(data) > 0 {
		in.Size = uint32(len(data))
		in.Data = &data[0]
	}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) //nolint:errcheck
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}
