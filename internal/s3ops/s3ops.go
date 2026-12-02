// Package s3ops 封装对象存储的元数据、标签、存储类与版本操作。
// 这些操作只对支持 S3 API 的连接生效；非 S3 连接会返回明确的错误。
package s3ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"OssManager/internal/config"
)

// ObjectMeta 是对象属性与可编辑元数据。
type ObjectMeta struct {
	ContentType        string            `json:"contentType"`
	CacheControl       string            `json:"cacheControl"`
	ContentDisposition string            `json:"contentDisposition"`
	ContentEncoding    string            `json:"contentEncoding"`
	StorageClass       string            `json:"storageClass"`
	ETag               string            `json:"etag"`
	VersionID          string            `json:"versionId"`
	Metadata           map[string]string `json:"metadata"`
	Tags               map[string]string `json:"tags"`
}

// ObjectVersion 是一个对象版本。
type ObjectVersion struct {
	Key          string `json:"key"`
	VersionID    string `json:"versionId"`
	IsLatest     bool   `json:"isLatest"`
	Size         int64  `json:"size"`
	LastModified string `json:"lastModified"`
	StorageClass string `json:"storageClass"`
	ETag         string `json:"etag"`
	DeleteMarker bool   `json:"deleteMarker"`
}

// GetObjectMeta 读取对象头、用户元数据与标签。
func GetObjectMeta(ctx context.Context, confPath, remote, bucket, key string) (ObjectMeta, error) {
	client := clientFor(confPath, remote)
	out, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return ObjectMeta{}, err
	}
	result := ObjectMeta{
		ContentType:        aws.ToString(out.ContentType),
		CacheControl:       aws.ToString(out.CacheControl),
		ContentDisposition: aws.ToString(out.ContentDisposition),
		ContentEncoding:    aws.ToString(out.ContentEncoding),
		StorageClass:       string(out.StorageClass),
		ETag:               strings.Trim(aws.ToString(out.ETag), `"`),
		VersionID:          aws.ToString(out.VersionId),
		Metadata:           map[string]string{},
		Tags:               map[string]string{},
	}
	for key, value := range out.Metadata {
		result.Metadata[key] = value
	}
	if tags, err := client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err == nil {
		for _, tag := range tags.TagSet {
			result.Tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
	}
	return result, nil
}

// PutObjectMeta 通过同对象复制更新元数据、HTTP 头与存储类，然后写入标签。
func PutObjectMeta(ctx context.Context, confPath, remote, bucket, key string, meta ObjectMeta) error {
	client := clientFor(confPath, remote)
	input := &s3.CopyObjectInput{
		Bucket:            aws.String(bucket),
		Key:               aws.String(key),
		CopySource:        aws.String(copySource(bucket, key, "")),
		MetadataDirective: types.MetadataDirectiveReplace,
		Metadata:          meta.Metadata,
	}
	if meta.ContentType != "" {
		input.ContentType = aws.String(meta.ContentType)
	}
	if meta.CacheControl != "" {
		input.CacheControl = aws.String(meta.CacheControl)
	}
	if meta.ContentDisposition != "" {
		input.ContentDisposition = aws.String(meta.ContentDisposition)
	}
	if meta.ContentEncoding != "" {
		input.ContentEncoding = aws.String(meta.ContentEncoding)
	}
	if meta.StorageClass != "" {
		input.StorageClass = types.StorageClass(meta.StorageClass)
	}
	if _, err := client.CopyObject(ctx, input); err != nil {
		return err
	}
	if meta.Tags != nil {
		if err := PutObjectTags(ctx, confPath, remote, bucket, key, meta.Tags); err != nil {
			return err
		}
	}
	return nil
}

// PutObjectTags 覆盖对象标签。
func PutObjectTags(ctx context.Context, confPath, remote, bucket, key string, tags map[string]string) error {
	client := clientFor(confPath, remote)
	set := make([]types.Tag, 0, len(tags))
	for tagKey, value := range tags {
		if strings.TrimSpace(tagKey) == "" {
			continue
		}
		set = append(set, types.Tag{Key: aws.String(tagKey), Value: aws.String(value)})
	}
	sort.Slice(set, func(i, j int) bool { return aws.ToString(set[i].Key) < aws.ToString(set[j].Key) })
	_, err := client.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Tagging: &types.Tagging{
			TagSet: set,
		},
	})
	return err
}

// SetStorageClass 修改对象存储类；Glacier 等归档类可再调用 RestoreObject。
func SetStorageClass(ctx context.Context, confPath, remote, bucket, key, class string) error {
	client := clientFor(confPath, remote)
	if strings.TrimSpace(class) == "" {
		return fmt.Errorf("存储类不能为空")
	}
	_, err := client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:            aws.String(bucket),
		Key:               aws.String(key),
		CopySource:        aws.String(copySource(bucket, key, "")),
		MetadataDirective: types.MetadataDirectiveCopy,
		StorageClass:      types.StorageClass(class),
	})
	return err
}

// RestoreObject 为归档对象发起恢复请求。
func RestoreObject(ctx context.Context, confPath, remote, bucket, key string, days int) error {
	client := clientFor(confPath, remote)
	if days <= 0 {
		days = 1
	}
	_, err := client.RestoreObject(ctx, &s3.RestoreObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		RestoreRequest: &types.RestoreRequest{
			Days: aws.Int32(int32(days)),
		},
	})
	return err
}

// ListVersions 返回前缀下的对象版本与删除标记。
func ListVersions(ctx context.Context, confPath, remote, bucket, prefix string, limit int) ([]ObjectVersion, error) {
	client := clientFor(confPath, remote)
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	paginator := s3.NewListObjectVersionsPaginator(client, &s3.ListObjectVersionsInput{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	var result []ObjectVersion
	for paginator.HasMorePages() && len(result) < limit {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, version := range page.Versions {
			result = append(result, ObjectVersion{
				Key:          aws.ToString(version.Key),
				VersionID:    aws.ToString(version.VersionId),
				IsLatest:     aws.ToBool(version.IsLatest),
				Size:         aws.ToInt64(version.Size),
				LastModified: formatTime(version.LastModified),
				StorageClass: string(version.StorageClass),
				ETag:         strings.Trim(aws.ToString(version.ETag), `"`),
			})
			if len(result) >= limit {
				break
			}
		}
		for _, marker := range page.DeleteMarkers {
			result = append(result, ObjectVersion{
				Key:          aws.ToString(marker.Key),
				VersionID:    aws.ToString(marker.VersionId),
				IsLatest:     aws.ToBool(marker.IsLatest),
				LastModified: formatTime(marker.LastModified),
				DeleteMarker: true,
			})
			if len(result) >= limit {
				break
			}
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Key != result[j].Key {
			return result[i].Key < result[j].Key
		}
		return result[i].LastModified > result[j].LastModified
	})
	return result, nil
}

// RestoreVersion 把指定历史版本复制为新的当前版本。
func RestoreVersion(ctx context.Context, confPath, remote, bucket, key, versionID string) error {
	client := clientFor(confPath, remote)
	if strings.TrimSpace(versionID) == "" {
		return fmt.Errorf("缺少版本号")
	}
	_, err := client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:            aws.String(bucket),
		Key:               aws.String(key),
		CopySource:        aws.String(copySource(bucket, key, versionID)),
		MetadataDirective: types.MetadataDirectiveCopy,
	})
	return err
}

// DeleteVersion 删除指定对象版本或删除标记。
func DeleteVersion(ctx context.Context, confPath, remote, bucket, key, versionID string) error {
	client := clientFor(confPath, remote)
	_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:    aws.String(bucket),
		Key:       aws.String(key),
		VersionId: aws.String(versionID),
	})
	return err
}

// GetBucketVersioning 返回桶版本状态：Enabled、Suspended 或空。
func GetBucketVersioning(ctx context.Context, confPath, remote, bucket string) (string, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket)})
	if err != nil {
		return "", err
	}
	return string(out.Status), nil
}

// SetBucketVersioning 启用或暂停桶版本控制。
func SetBucketVersioning(ctx context.Context, confPath, remote, bucket string, enabled bool) error {
	client := clientFor(confPath, remote)
	status := types.BucketVersioningStatusSuspended
	if enabled {
		status = types.BucketVersioningStatusEnabled
	}
	_, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{
			Status: status,
		},
	})
	return err
}

// LifecycleRule 是一条简化的生命周期规则。
type LifecycleRule struct {
	ID             string `json:"id"`
	Prefix         string `json:"prefix"`
	ExpiryDays     int    `json:"expiryDays"`
	NoncurrentDays int    `json:"noncurrentDays"`
	AbortMpuDays   int    `json:"abortMpuDays"`
	Status         string `json:"status"`
}

// GetBucketLifecycle 返回桶的生命周期规则；未配置时返回空列表。
func GetBucketLifecycle(ctx context.Context, confPath, remote, bucket string) ([]LifecycleRule, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(bucket)})
	if err != nil {
		if errorCode(err) == "NoSuchLifecycleConfiguration" {
			return []LifecycleRule{}, nil
		}
		return nil, err
	}
	result := make([]LifecycleRule, 0, len(out.Rules))
	for _, rule := range out.Rules {
		item := LifecycleRule{
			ID:     aws.ToString(rule.ID),
			Status: string(rule.Status),
		}
		if rule.Filter != nil {
			item.Prefix = aws.ToString(rule.Filter.Prefix)
		}
		if rule.Expiration != nil {
			item.ExpiryDays = int(aws.ToInt32(rule.Expiration.Days))
		}
		if rule.NoncurrentVersionExpiration != nil {
			item.NoncurrentDays = int(aws.ToInt32(rule.NoncurrentVersionExpiration.NoncurrentDays))
		}
		if rule.AbortIncompleteMultipartUpload != nil {
			item.AbortMpuDays = int(aws.ToInt32(rule.AbortIncompleteMultipartUpload.DaysAfterInitiation))
		}
		if item.Status == "" {
			item.Status = "Enabled"
		}
		result = append(result, item)
	}
	return result, nil
}

// PutBucketLifecycle 覆盖写入桶的生命周期规则；规则为空时删除全部配置。
func PutBucketLifecycle(ctx context.Context, confPath, remote, bucket string, rules []LifecycleRule) error {
	client := clientFor(confPath, remote)
	if len(rules) == 0 {
		_, err := client.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String(bucket)})
		return err
	}
	converted := make([]types.LifecycleRule, 0, len(rules))
	for _, rule := range rules {
		if rule.Status != "Enabled" && rule.Status != "Disabled" {
			rule.Status = "Enabled"
		}
		item := types.LifecycleRule{
			ID:     aws.String(rule.ID),
			Status: types.ExpirationStatus(rule.Status),
			Filter: &types.LifecycleRuleFilter{Prefix: aws.String(rule.Prefix)},
		}
		if rule.ExpiryDays > 0 {
			item.Expiration = &types.LifecycleExpiration{Days: aws.Int32(int32(rule.ExpiryDays))}
		}
		if rule.NoncurrentDays > 0 {
			item.NoncurrentVersionExpiration = &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(int32(rule.NoncurrentDays))}
		}
		if rule.AbortMpuDays > 0 {
			item.AbortIncompleteMultipartUpload = &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(int32(rule.AbortMpuDays))}
		}
		converted = append(converted, item)
	}
	_, err := client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket:                 aws.String(bucket),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: converted},
	})
	return err
}

// CorsRule 是一条 CORS 规则。
type CorsRule struct {
	AllowedOrigins []string `json:"allowedOrigins"`
	AllowedMethods []string `json:"allowedMethods"`
	AllowedHeaders []string `json:"allowedHeaders"`
	ExposeHeaders  []string `json:"exposeHeaders"`
	MaxAgeSeconds  int      `json:"maxAgeSeconds"`
}

// GetBucketCors 返回桶的 CORS 规则；未配置时返回空列表。
func GetBucketCors(ctx context.Context, confPath, remote, bucket string) ([]CorsRule, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String(bucket)})
	if err != nil {
		if errorCode(err) == "NoSuchCORSConfiguration" {
			return []CorsRule{}, nil
		}
		return nil, err
	}
	result := make([]CorsRule, 0, len(out.CORSRules))
	for _, rule := range out.CORSRules {
		item := CorsRule{
			AllowedOrigins: rule.AllowedOrigins,
			AllowedMethods: rule.AllowedMethods,
			AllowedHeaders: rule.AllowedHeaders,
			ExposeHeaders:  rule.ExposeHeaders,
			MaxAgeSeconds:  int(aws.ToInt32(rule.MaxAgeSeconds)),
		}
		result = append(result, item)
	}
	return result, nil
}

// PutBucketCors 覆盖写入 CORS 规则；规则为空时删除配置。
func PutBucketCors(ctx context.Context, confPath, remote, bucket string, rules []CorsRule) error {
	client := clientFor(confPath, remote)
	if len(rules) == 0 {
		_, err := client.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: aws.String(bucket)})
		return err
	}
	converted := make([]types.CORSRule, 0, len(rules))
	for _, rule := range rules {
		methods := make([]string, 0, len(rule.AllowedMethods))
		for _, method := range rule.AllowedMethods {
			methods = append(methods, strings.ToUpper(strings.TrimSpace(method)))
		}
		item := types.CORSRule{
			AllowedOrigins: rule.AllowedOrigins,
			AllowedMethods: methods,
			AllowedHeaders: rule.AllowedHeaders,
			ExposeHeaders:  rule.ExposeHeaders,
		}
		if rule.MaxAgeSeconds > 0 {
			item.MaxAgeSeconds = aws.Int32(int32(rule.MaxAgeSeconds))
		}
		converted = append(converted, item)
	}
	_, err := client.PutBucketCors(ctx, &s3.PutBucketCorsInput{
		Bucket:            aws.String(bucket),
		CORSConfiguration: &types.CORSConfiguration{CORSRules: converted},
	})
	return err
}

// BucketWebsite 是静态网站托管配置。
type BucketWebsite struct {
	IndexDocument string `json:"indexDocument"`
	ErrorDocument string `json:"errorDocument"`
}

// GetBucketWebsite 返回静态网站配置；未配置时返回空结构。
func GetBucketWebsite(ctx context.Context, confPath, remote, bucket string) (BucketWebsite, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetBucketWebsite(ctx, &s3.GetBucketWebsiteInput{Bucket: aws.String(bucket)})
	if err != nil {
		if errorCode(err) == "NoSuchWebsiteConfiguration" {
			return BucketWebsite{}, nil
		}
		return BucketWebsite{}, err
	}
	result := BucketWebsite{}
	if out.IndexDocument != nil {
		result.IndexDocument = aws.ToString(out.IndexDocument.Suffix)
	}
	if out.ErrorDocument != nil {
		result.ErrorDocument = aws.ToString(out.ErrorDocument.Key)
	}
	return result, nil
}

// PutBucketWebsite 配置静态网站托管；索引文档为空时删除配置。
func PutBucketWebsite(ctx context.Context, confPath, remote, bucket string, site BucketWebsite) error {
	client := clientFor(confPath, remote)
	if strings.TrimSpace(site.IndexDocument) == "" {
		_, err := client.DeleteBucketWebsite(ctx, &s3.DeleteBucketWebsiteInput{Bucket: aws.String(bucket)})
		return err
	}
	input := &s3.PutBucketWebsiteInput{
		Bucket: aws.String(bucket),
		WebsiteConfiguration: &types.WebsiteConfiguration{
			IndexDocument: &types.IndexDocument{Suffix: aws.String(site.IndexDocument)},
		},
	}
	if strings.TrimSpace(site.ErrorDocument) != "" {
		input.WebsiteConfiguration.ErrorDocument = &types.ErrorDocument{Key: aws.String(site.ErrorDocument)}
	}
	_, err := client.PutBucketWebsite(ctx, input)
	return err
}

// BucketEncryption 是桶默认加密配置。
type BucketEncryption struct {
	Algorithm string `json:"algorithm"`
	KMSKeyID  string `json:"kmsKeyId"`
}

// GetBucketEncryption 返回桶默认加密；未配置时返回空结构（多数实现对未加密桶默认 SSE-S3）。
func GetBucketEncryption(ctx context.Context, confPath, remote, bucket string) (BucketEncryption, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String(bucket)})
	if err != nil {
		return BucketEncryption{}, nil
	}
	result := BucketEncryption{}
	if out.ServerSideEncryptionConfiguration != nil && len(out.ServerSideEncryptionConfiguration.Rules) > 0 {
		apply := out.ServerSideEncryptionConfiguration.Rules[0].ApplyServerSideEncryptionByDefault
		if apply != nil {
			result.Algorithm = string(apply.SSEAlgorithm)
			result.KMSKeyID = aws.ToString(apply.KMSMasterKeyID)
		}
	}
	return result, nil
}

// PutBucketEncryption 设置桶默认加密；algorithm 为空时删除配置（回到服务默认）。
func PutBucketEncryption(ctx context.Context, confPath, remote, bucket string, enc BucketEncryption) error {
	client := clientFor(confPath, remote)
	algorithm := types.ServerSideEncryption(strings.ToUpper(strings.TrimSpace(enc.Algorithm)))
	if algorithm == "" {
		_, err := client.DeleteBucketEncryption(ctx, &s3.DeleteBucketEncryptionInput{Bucket: aws.String(bucket)})
		return err
	}
	apply := &types.ServerSideEncryptionByDefault{SSEAlgorithm: algorithm}
	if algorithm == types.ServerSideEncryptionAwsKms && strings.TrimSpace(enc.KMSKeyID) != "" {
		apply.KMSMasterKeyID = aws.String(strings.TrimSpace(enc.KMSKeyID))
	}
	_, err := client.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{
		Bucket: aws.String(bucket),
		ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
			Rules: []types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: apply}},
		},
	})
	return err
}

// ObjectLockConfig 是桶对象锁配置。
type ObjectLockConfig struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
	Days    int    `json:"days"`
}

// GetObjectLockConfig 返回对象锁状态与默认保留规则。
func GetObjectLockConfig(ctx context.Context, confPath, remote, bucket string) (ObjectLockConfig, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(bucket)})
	if err != nil {
		return ObjectLockConfig{}, nil
	}
	result := ObjectLockConfig{}
	if out.ObjectLockConfiguration != nil {
		if out.ObjectLockConfiguration.ObjectLockEnabled == types.ObjectLockEnabledEnabled {
			result.Enabled = true
		}
		if out.ObjectLockConfiguration.Rule != nil && out.ObjectLockConfiguration.Rule.DefaultRetention != nil {
			result.Mode = string(out.ObjectLockConfiguration.Rule.DefaultRetention.Mode)
			result.Days = int(aws.ToInt32(out.ObjectLockConfiguration.Rule.DefaultRetention.Days))
		}
	}
	return result, nil
}

// PutObjectLockConfig 设置对象锁默认保留；enabled 为 false 时仅保留开关，清除默认保留规则。
func PutObjectLockConfig(ctx context.Context, confPath, remote, bucket string, lock ObjectLockConfig) error {
	client := clientFor(confPath, remote)
	config := &types.ObjectLockConfiguration{}
	if lock.Enabled {
		config.ObjectLockEnabled = types.ObjectLockEnabledEnabled
		if lock.Days > 0 {
			mode := types.ObjectLockRetentionMode(strings.ToUpper(strings.TrimSpace(lock.Mode)))
			if mode != types.ObjectLockRetentionModeCompliance && mode != types.ObjectLockRetentionModeGovernance {
				return fmt.Errorf("保留模式只支持 governance 或 compliance")
			}
			config.Rule = &types.ObjectLockRule{
				DefaultRetention: &types.DefaultRetention{Mode: mode, Days: aws.Int32(int32(lock.Days))},
			}
		}
	}
	_, err := client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
		Bucket:                  aws.String(bucket),
		ObjectLockConfiguration: config,
	})
	return err
}

// GetBucketReplication 返回复制配置 JSON；未配置时返回空字符串。
func GetBucketReplication(ctx context.Context, confPath, remote, bucket string) (string, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: aws.String(bucket)})
	if err != nil {
		return "", nil
	}
	if out.ReplicationConfiguration == nil {
		return "", nil
	}
	data, err := json.MarshalIndent(out.ReplicationConfiguration, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// PutBucketReplication 从 JSON 写入复制配置；text 为空时删除配置。
func PutBucketReplication(ctx context.Context, confPath, remote, bucket, text string) error {
	client := clientFor(confPath, remote)
	if strings.TrimSpace(text) == "" {
		_, err := client.DeleteBucketReplication(ctx, &s3.DeleteBucketReplicationInput{Bucket: aws.String(bucket)})
		return err
	}
	var config types.ReplicationConfiguration
	if err := json.Unmarshal([]byte(text), &config); err != nil {
		return fmt.Errorf("复制配置 JSON 格式不正确：%w", err)
	}
	if aws.ToString(config.Role) == "" {
		return fmt.Errorf("复制配置需要 role 字段（IAM 角色 ARN）")
	}
	_, err := client.PutBucketReplication(ctx, &s3.PutBucketReplicationInput{
		Bucket:                   aws.String(bucket),
		ReplicationConfiguration: &config,
	})
	return err
}

// PagedEntry 是分页列举返回的单个条目，JSON 字段与 rclonefs.Entry 一致。
type PagedEntry struct {
	Name    string `json:"name"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
}

// ListPage 是一次分页列举结果；Cursor 非空表示还有更多。
type ListPage struct {
	Entries []PagedEntry `json:"entries"`
	Cursor  string       `json:"cursor"`
}

// ListBucketsPaged 分页列举桶；cursor 为上一页返回的 ContinuationToken。
func ListBucketsPaged(ctx context.Context, confPath, remote string, cursor string, limit int) (ListPage, error) {
	client := clientFor(confPath, remote)
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	input := &s3.ListBucketsInput{MaxBuckets: aws.Int32(int32(limit))}
	if cursor != "" {
		input.ContinuationToken = aws.String(cursor)
	}
	out, err := client.ListBuckets(ctx, input)
	if err != nil {
		return ListPage{}, err
	}
	page := ListPage{Entries: []PagedEntry{}}
	for _, item := range out.Buckets {
		page.Entries = append(page.Entries, PagedEntry{
			Name:    aws.ToString(item.Name),
			IsDir:   true,
			ModTime: formatTime(item.CreationDate),
		})
	}
	page.Cursor = aws.ToString(out.ContinuationToken)
	return page, nil
}

// ListPaged 用 ListObjectsV2 按分隔符分层分页列举桶内前缀；prefix 为空表示桶根。
// 目录由 CommonPrefixes 合成，目录与对象都按名称排序。
func ListPaged(ctx context.Context, confPath, remote, bucket, prefix, cursor string, limit int) (ListPage, error) {
	client := clientFor(confPath, remote)
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	input := &s3.ListObjectsV2Input{
		Bucket:    aws.String(bucket),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String("/"),
		MaxKeys:   aws.Int32(int32(limit)),
	}
	if cursor != "" {
		input.ContinuationToken = aws.String(cursor)
	}
	out, err := client.ListObjectsV2(ctx, input)
	if err != nil {
		return ListPage{}, err
	}
	page := ListPage{Entries: []PagedEntry{}}
	for _, item := range out.CommonPrefixes {
		name := strings.TrimSuffix(aws.ToString(item.Prefix), "/")
		name = strings.TrimPrefix(name, prefix)
		if name == "" {
			continue
		}
		page.Entries = append(page.Entries, PagedEntry{Name: name, IsDir: true})
	}
	for _, item := range out.Contents {
		name := strings.TrimPrefix(aws.ToString(item.Key), prefix)
		if name == "" {
			continue
		}
		page.Entries = append(page.Entries, PagedEntry{
			Name:    name,
			Size:    aws.ToInt64(item.Size),
			ModTime: formatTime(item.LastModified),
		})
	}
	sort.SliceStable(page.Entries, func(i, j int) bool {
		if page.Entries[i].IsDir != page.Entries[j].IsDir {
			return page.Entries[i].IsDir
		}
		return page.Entries[i].Name < page.Entries[j].Name
	})
	if aws.ToBool(out.IsTruncated) {
		page.Cursor = aws.ToString(out.NextContinuationToken)
	}
	return page, nil
}

// ObjectACL 是对象 ACL 信息。
type ObjectACL struct {
	Owner  string   `json:"owner"`
	Grants []string `json:"grants"`
	Canned string   `json:"canned"`
}

// GetObjectAcl 读取对象 ACL 并归纳为可读条目。
func GetObjectAcl(ctx context.Context, confPath, remote, bucket, key string) (ObjectACL, error) {
	client := clientFor(confPath, remote)
	out, err := client.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return ObjectACL{}, err
	}
	result := ObjectACL{Owner: aws.ToString(out.Owner.DisplayName), Grants: []string{}}
	if result.Owner == "" {
		result.Owner = aws.ToString(out.Owner.ID)
	}
	for _, grant := range out.Grants {
		who := ""
		if grant.Grantee != nil {
			who = aws.ToString(grant.Grantee.DisplayName)
			if who == "" {
				who = aws.ToString(grant.Grantee.ID)
			}
			if who == "" && grant.Grantee.URI != nil {
				who = aws.ToString(grant.Grantee.URI)
			}
		}
		result.Grants = append(result.Grants, who+"："+string(grant.Permission))
	}
	// canned 判断：全部私有 / 含公共读。
	public := false
	for _, grant := range result.Grants {
		if strings.Contains(grant, "AllUsers") {
			public = true
		}
	}
	if public {
		result.Canned = "public-read"
	} else {
		result.Canned = "private"
	}
	return result, nil
}

// PutObjectAcl 用 canned ACL 覆盖对象访问权限（private 或 public-read）。
func PutObjectAcl(ctx context.Context, confPath, remote, bucket, key, acl string) error {
	client := clientFor(confPath, remote)
	value := types.ObjectCannedACL(strings.ToLower(strings.TrimSpace(acl)))
	if value != types.ObjectCannedACLPrivate && value != types.ObjectCannedACLPublicRead {
		return fmt.Errorf("ACL 只支持 private 或 public-read")
	}
	_, err := client.PutObjectAcl(ctx, &s3.PutObjectAclInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		ACL:    value,
	})
	return err
}

// errorCode 提取 S3 API 错误码，用于区分「未配置」与真正的失败。
func errorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

func clientFor(confPath, remote string) *s3.Client {
	opts := config.RemoteOptions(confPath, remote)
	region := opts["region"]
	if region == "" {
		region = "us-east-1"
	}
	cfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(opts["access_key_id"], opts["secret_access_key"], opts["session_token"]),
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint := opts["endpoint"]; endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = true
	})
}

// copySource 构造 CopySource，历史版本通过 versionId 查询参数指定。
func copySource(bucket, key, versionID string) string {
	source := url.PathEscape(bucket) + "/" + url.PathEscape(key)
	if versionID != "" {
		source += "?versionId=" + url.QueryEscape(versionID)
	}
	return source
}

// formatTime 把 S3 返回的时间（UTC）转成本机时区后格式化，供文件列表展示。
func formatTime(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.Local().Format("2006-01-02 15:04:05")
}
