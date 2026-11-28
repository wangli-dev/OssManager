package remote

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"OssManager/internal/vault"
)

// ConnectionString 由连接定义构造 rclone 连接串，用于保存前的连通性测试。
func ConnectionString(def Definition) (string, error) {
	if strings.TrimSpace(def.Endpoint) == "" && !isAzureBlob(def.Type) && !isB2(def.Type) &&
		!(isS3(def.Type) && strings.EqualFold(s3Provider(def), "AWS")) {
		return "", errors.New("端点不能为空")
	}
	if strings.TrimSpace(def.Account) == "" {
		return "", errors.New("账号不能为空")
	}
	quote := func(value string) string {
		return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
	}
	var parts []string
	switch {
	case isS3(def.Type):
		provider := s3Provider(def)
		parts = append(parts, "s3",
			"provider="+quote(provider),
			"env_auth="+quote("false"),
			"endpoint="+quote(def.Endpoint),
			"access_key_id="+quote(def.Account),
		)
		if def.Secret != "" {
			parts = append(parts, "secret_access_key="+quote(def.Secret))
		}
		if def.Region != "" {
			parts = append(parts, "region="+quote(def.Region))
		}
		if def.SessionToken != "" {
			parts = append(parts, "session_token="+quote(def.SessionToken))
		}
		if def.PathStyle {
			parts = append(parts, "force_path_style="+quote("true"))
		}
	case strings.EqualFold(def.Type, "webdav"):
		parts = append(parts, "webdav",
			"url="+quote(def.Endpoint),
			"vendor="+quote("other"),
			"user="+quote(def.Account),
		)
		if def.Secret != "" {
			parts = append(parts, "pass="+quote(def.Secret))
		}
	case strings.EqualFold(def.Type, "sftp"):
		parts = append(parts, "sftp",
			"host="+quote(def.Endpoint),
			"user="+quote(def.Account),
		)
		if def.Secret != "" {
			parts = append(parts, "pass="+quote(def.Secret))
		}
		if def.KeyFile != "" {
			parts = append(parts, "key_file="+quote(def.KeyFile))
		}
		if def.KeyUseAgent {
			parts = append(parts, "key_use_agent="+quote("true"))
		}
	case strings.EqualFold(def.Type, "ftp"):
		parts = append(parts, "ftp",
			"host="+quote(def.Endpoint),
			"user="+quote(def.Account),
		)
		if def.Secret != "" {
			parts = append(parts, "pass="+quote(def.Secret))
		}
		if def.UseTLS {
			parts = append(parts, "tls="+quote("true"), "explicit_tls="+quote("true"))
		}
	case isAzureBlob(def.Type):
		parts = append(parts, "azureblob",
			"account="+quote(def.Account),
			"env_auth="+quote("false"),
		)
		if def.Secret != "" {
			parts = append(parts, "key="+quote(def.Secret))
		}
		if def.Endpoint != "" {
			parts = append(parts, "endpoint="+quote(def.Endpoint))
		}
	case isB2(def.Type):
		parts = append(parts, "b2",
			"account="+quote(def.Account),
		)
		if def.Secret != "" {
			parts = append(parts, "key="+quote(def.Secret))
		}
		if def.Endpoint != "" {
			parts = append(parts, "endpoint="+quote(def.Endpoint))
		}
	case isSwift(def.Type):
		parts = append(parts, "swift",
			"auth="+quote(def.Endpoint),
			"user="+quote(def.Account),
		)
		if def.Secret != "" {
			parts = append(parts, "key="+quote(def.Secret))
		}
		if def.Tenant != "" {
			parts = append(parts, "tenant="+quote(def.Tenant))
		}
		if def.Region != "" {
			parts = append(parts, "region="+quote(def.Region))
		}
	default:
		return "", errors.New("不支持的连接类型：" + def.Type)
	}
	return ":" + strings.Join(parts, ",") + ":", nil
}

// Definition 是新增或编辑连接时提交的字段。
type Definition struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Type        string `json:"type"`
	Endpoint    string `json:"endpoint"`
	Account     string `json:"account"`
	Secret      string `json:"secret"`
	Region      string `json:"region"`
	// Provider 是 S3 服务商标识（AWS、Minio、Alibaba、TencentCOS 等）；
	// 旧连接为空时按连接类型推断。
	Provider string `json:"provider,omitempty"`
	// KeyFile 是 SFTP 私钥路径；KeyUseAgent 表示使用 ssh-agent。
	KeyFile     string `json:"keyFile,omitempty"`
	KeyUseAgent bool   `json:"keyUseAgent,omitempty"`
	// UseTLS 用于 FTP 显式 TLS；PathStyle 强制 S3 路径风格访问。
	UseTLS    bool `json:"useTls,omitempty"`
	PathStyle bool `json:"pathStyle,omitempty"`
	// SessionToken 是 S3 临时凭据；Tenant 用于 Swift。
	SessionToken string `json:"sessionToken,omitempty"`
	Tenant       string `json:"tenant,omitempty"`
}

type section struct {
	name  string
	pairs map[string]string
	order []string
}

func parse(data string) []*section {
	var result []*section
	var current *section
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			current = &section{name: strings.TrimSpace(line[1 : len(line)-1]), pairs: map[string]string{}}
			result = append(result, current)
			continue
		}
		if current == nil {
			continue
		}
		if index := strings.Index(line, "="); index > 0 {
			key := strings.TrimSpace(line[:index])
			value := strings.TrimSpace(line[index+1:])
			if _, ok := current.pairs[key]; !ok {
				current.order = append(current.order, key)
			}
			current.pairs[key] = value
		}
	}
	return result
}

func render(sections []*section) string {
	var builder strings.Builder
	for _, item := range sections {
		builder.WriteString("[" + item.name + "]\n")
		for _, key := range item.order {
			builder.WriteString(key + " = " + item.pairs[key] + "\n")
		}
		builder.WriteString("\n")
	}
	return builder.String()
}

func indexOf(sections []*section, name string) int {
	for i, item := range sections {
		if strings.EqualFold(item.name, name) {
			return i
		}
	}
	return -1
}

func isS3(kind string) bool {
	kind = strings.ToLower(kind)
	return kind == "s3" || kind == "minio" || kind == "alibaba" || strings.Contains(kind, "s3 兼容") || strings.Contains(kind, "阿里云")
}

func isAzureBlob(kind string) bool {
	kind = strings.ToLower(kind)
	return kind == "azureblob" || kind == "azure" || strings.Contains(kind, "azure")
}

func isB2(kind string) bool {
	kind = strings.ToLower(kind)
	return kind == "b2" || strings.Contains(kind, "backblaze")
}

func isSwift(kind string) bool {
	kind = strings.ToLower(kind)
	return kind == "swift" || strings.Contains(kind, "openstack")
}

// s3Provider 返回 S3 服务商标识；旧连接没有 provider 时按类型推断。
func s3Provider(def Definition) string {
	if strings.TrimSpace(def.Provider) != "" {
		return strings.TrimSpace(def.Provider)
	}
	if isMinio(def.Type) {
		return "Minio"
	}
	if isAlibaba(def.Type) {
		return "Alibaba"
	}
	return "Other"
}

func isAlibaba(kind string) bool {
	kind = strings.ToLower(kind)
	return kind == "alibaba" || strings.Contains(kind, "阿里云")
}

func isMinio(kind string) bool {
	kind = strings.ToLower(kind)
	return kind == "minio" || strings.Contains(kind, "minio")
}

// removeKey 移除不再适用的可选字段，避免切换协议后残留旧配置。
func removeKey(section *section, key string) {
	if _, ok := section.pairs[key]; !ok {
		return
	}
	delete(section.pairs, key)
	for index, name := range section.order {
		if name == key {
			section.order = append(section.order[:index], section.order[index+1:]...)
			break
		}
	}
}

func apply(section *section, def Definition) {
	set := func(key, value string) {
		if _, ok := section.pairs[key]; !ok {
			section.order = append(section.order, key)
		}
		section.pairs[key] = value
	}
	switch {
	case isS3(def.Type):
		set("type", "s3")
		set("provider", s3Provider(def))
		set("env_auth", "false")
		set("endpoint", def.Endpoint)
		set("access_key_id", def.Account)
		if def.Secret != "" {
			set("secret_access_key", def.Secret)
		}
		set("region", def.Region)
		if def.SessionToken != "" {
			set("session_token", def.SessionToken)
		} else {
			removeKey(section, "session_token")
		}
		if def.PathStyle {
			set("force_path_style", "true")
		} else {
			removeKey(section, "force_path_style")
		}
	case strings.EqualFold(def.Type, "webdav"):
		set("type", "webdav")
		set("url", def.Endpoint)
		set("user", def.Account)
		set("vendor", "other")
		if def.Secret != "" {
			set("pass", def.Secret)
		}
	case strings.EqualFold(def.Type, "ftp"):
		set("type", "ftp")
		set("host", def.Endpoint)
		set("user", def.Account)
		if def.Secret != "" {
			set("pass", def.Secret)
		}
		if def.UseTLS {
			set("tls", "true")
			set("explicit_tls", "true")
		} else {
			removeKey(section, "tls")
			removeKey(section, "explicit_tls")
		}
	case isAzureBlob(def.Type):
		set("type", "azureblob")
		set("account", def.Account)
		set("env_auth", "false")
		if def.Secret != "" {
			set("key", def.Secret)
		}
		if def.Endpoint != "" {
			set("endpoint", def.Endpoint)
		} else {
			removeKey(section, "endpoint")
		}
	case isB2(def.Type):
		set("type", "b2")
		set("account", def.Account)
		if def.Secret != "" {
			set("key", def.Secret)
		}
		if def.Endpoint != "" {
			set("endpoint", def.Endpoint)
		} else {
			removeKey(section, "endpoint")
		}
	case isSwift(def.Type):
		set("type", "swift")
		set("auth", def.Endpoint)
		set("user", def.Account)
		if def.Secret != "" {
			set("key", def.Secret)
		}
		if def.Tenant != "" {
			set("tenant", def.Tenant)
		} else {
			removeKey(section, "tenant")
		}
		if def.Region != "" {
			set("region", def.Region)
		} else {
			removeKey(section, "region")
		}
	default:
		set("type", "sftp")
		set("host", def.Endpoint)
		set("user", def.Account)
		if def.Secret != "" {
			set("pass", def.Secret)
		}
		if def.KeyFile != "" {
			set("key_file", def.KeyFile)
		} else {
			removeKey(section, "key_file")
		}
		if def.KeyUseAgent {
			set("key_use_agent", "true")
		} else {
			removeKey(section, "key_use_agent")
		}
	}
	if def.DisplayName != "" {
		set("description", def.DisplayName)
	}
}

func writeAtomic(path, content string) error {
	return vault.WriteFileAtomic(path, []byte(content))
}

// Save 新增或更新连接；更新时保留未识别的字段。
func Save(confPath string, def Definition, exists bool) error {
	if strings.TrimSpace(def.Name) == "" || strings.TrimSpace(def.Account) == "" {
		return errors.New("名称和账号不能为空")
	}
	if strings.TrimSpace(def.Endpoint) == "" && !isAzureBlob(def.Type) && !isB2(def.Type) &&
		!(isS3(def.Type) && strings.EqualFold(s3Provider(def), "AWS")) {
		return errors.New("端点不能为空")
	}
	data, err := vault.ReadFile(confPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	sections := parse(string(data))
	index := indexOf(sections, def.Name)
	if exists && index < 0 {
		return errors.New("连接不存在，请刷新列表")
	}
	if !exists && index >= 0 {
		return errors.New("连接名称已存在")
	}
	keyAuth := strings.EqualFold(def.Type, "sftp") && (strings.TrimSpace(def.KeyFile) != "" || def.KeyUseAgent)
	if !exists && strings.TrimSpace(def.Secret) == "" && !keyAuth {
		return errors.New("新增连接必须填写密钥，或为 SFTP 选择私钥/ssh-agent")
	}
	var target *section
	if index >= 0 {
		target = sections[index]
	} else {
		target = &section{name: def.Name, pairs: map[string]string{}}
		sections = append(sections, target)
	}
	apply(target, def)
	return writeAtomic(confPath, render(sections))
}

// Delete 删除连接。
func Delete(confPath, name string) error {
	data, err := vault.ReadFile(confPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	sections := parse(string(data))
	index := indexOf(sections, name)
	if index < 0 {
		return errors.New("连接不存在")
	}
	sections = append(sections[:index], sections[index+1:]...)
	return writeAtomic(confPath, render(sections))
}

// Rename 修改内部连接名；显示名保持不变。
func Rename(confPath, oldName, newName string) error {
	if strings.TrimSpace(newName) == "" || strings.ContainsAny(newName, "[] ") {
		return errors.New("新名称不能为空，也不能包含空格或方括号")
	}
	data, err := vault.ReadFile(confPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	sections := parse(string(data))
	index := indexOf(sections, oldName)
	if index < 0 {
		return errors.New("连接不存在")
	}
	if indexOf(sections, newName) >= 0 {
		return errors.New("新名称已存在")
	}
	sections[index].name = newName
	return writeAtomic(confPath, render(sections))
}

// Names 返回配置文件中的连接名，用于校验。
func Names(confPath string) []string {
	data, err := vault.ReadFile(confPath)
	if err != nil {
		return nil
	}
	sections := parse(string(data))
	result := make([]string, 0, len(sections))
	for _, item := range sections {
		result = append(result, item.name)
	}
	sort.Strings(result)
	return result
}

// Describe 返回用于错误提示的描述。
func Describe(name string) string {
	return fmt.Sprintf("连接 %s", name)
}

// rawSection 是配置文件中的一段原文，用于导入时尽量保留未识别字段。
type rawSection struct {
	name string
	text string
}

// splitSections 按 [name] 切分配置原文；第一个段之前的注释不处理。
func splitSections(data string) []rawSection {
	lines := strings.Split(strings.ReplaceAll(data, "\r\n", "\n"), "\n")
	var result []rawSection
	var current *rawSection
	var builder strings.Builder
	flush := func() {
		if current != nil {
			current.text = builder.String()
			result = append(result, *current)
		}
		builder.Reset()
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			flush()
			current = &rawSection{name: strings.TrimSpace(trimmed[1 : len(trimmed)-1])}
			builder.WriteString(line + "\n")
			continue
		}
		if current != nil {
			builder.WriteString(line + "\n")
		}
	}
	flush()
	return result
}

// ImportFile 把另一个 rclone.conf 中的连接合并到当前配置；overwrite 控制同名连接是否覆盖。
func ImportFile(confPath, sourcePath string, overwrite bool) (int, int, int, error) {
	if strings.EqualFold(filepath.Clean(confPath), filepath.Clean(sourcePath)) {
		return 0, 0, 0, errors.New("不能导入当前正在使用的配置文件")
	}
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		return 0, 0, 0, err
	}
	if strings.Contains(string(source), "RCLONE_ENCRYPT_V0:") {
		return 0, 0, 0, errors.New("加密的 rclone.conf 需要先解密")
	}
	currentData, err := vault.ReadFile(confPath)
	if err != nil && !os.IsNotExist(err) {
		return 0, 0, 0, err
	}
	current := splitSections(string(currentData))
	byName := map[string]int{}
	for index, item := range current {
		byName[strings.ToLower(item.name)] = index
	}
	created, updated, skipped := 0, 0, 0
	for _, item := range splitSections(string(source)) {
		if item.name == "" {
			continue
		}
		key := strings.ToLower(item.name)
		if index, exists := byName[key]; exists {
			if !overwrite {
				skipped++
				continue
			}
			current[index].text = item.text
			updated++
			continue
		}
		byName[key] = len(current)
		current = append(current, item)
		created++
	}
	var builder strings.Builder
	for _, item := range current {
		builder.WriteString(strings.TrimRight(item.text, "\n"))
		builder.WriteString("\n\n")
	}
	return created, updated, skipped, vault.WriteFileAtomic(confPath, []byte(builder.String()))
}
