// Package s3ops 封装对象存储的元数据、标签、存储类与版本操作。
// 这些操作只对支持 S3 API 的连接生效；非 S3 连接会返回明确的错误。
package s3ops

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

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

func formatTime(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.Format("2006-01-02 15:04:05")
}
