package s3blob

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/rushteam/beauty/pkg/store/blob"
)

const maxMultipartParts = 10_000

// ErrMultipartNotFound 表示指定 key 的分片会话不存在。
var ErrMultipartNotFound = errors.New("s3blob: multipart upload not found")

// MultipartPart 描述已上传的分片。CompleteMultipartUpload 使用 Number 和 ETag。
type MultipartPart struct {
	Number int
	ETag   string
	Size   int64
}

// PresignedPartOptions 指定要签入分片请求的长度及 Base64 MD5。零值不绑定额外请求头。
type PresignedPartOptions struct {
	ContentLength *int64
	ContentMD5    string
}

// CreateMultipartUpload 创建分片会话。调用方须保存 key 和返回的 upload ID。
func (b *Bucket) CreateMultipartUpload(ctx context.Context, key string, opts *blob.PutOptions) (string, error) {
	name, err := b.object(key)
	if err != nil {
		return "", err
	}
	var o blob.PutOptions
	if opts != nil {
		o = *opts
	}
	core := minio.Core{Client: b.client}
	id, err := core.NewMultipartUpload(ctx, b.bucket, name, minio.PutObjectOptions{
		ContentType: o.ContentType, UserMetadata: o.Metadata,
	})
	return id, multipartError(err)
}

// PresignedUploadPartURL 返回指定分片的限时 PUT URL 和必须发送的请求头。
// 客户端应保存 S3 响应的 ETag。同一分片号可以重传。
func (b *Bucket) PresignedUploadPartURL(ctx context.Context, key, uploadID string, number int, expires time.Duration, opts *PresignedPartOptions) (*url.URL, http.Header, error) {
	name, err := b.multipartObject(key, uploadID)
	if err != nil {
		return nil, nil, err
	}
	if number < 1 || number > maxMultipartParts {
		return nil, nil, errors.New("s3blob: part number must be between 1 and 10000")
	}
	var o PresignedPartOptions
	if opts != nil {
		o = *opts
	}
	headers, err := uploadHeaders("", o.ContentLength, o.ContentMD5)
	if err != nil {
		return nil, nil, err
	}
	query := url.Values{"uploadId": {uploadID}, "partNumber": {strconv.Itoa(number)}}
	return b.presignUpload(ctx, name, expires, query, headers)
}

// ListMultipartParts 从 marker（初始为零）之后分页列出已上传的分片。
// next 为零表示已读完。可据此恢复上传进度。
func (b *Bucket) ListMultipartParts(ctx context.Context, key, uploadID string, marker, limit int) (parts []MultipartPart, next int, err error) {
	name, err := b.multipartObject(key, uploadID)
	if err != nil {
		return nil, 0, err
	}
	if marker < 0 || marker > maxMultipartParts || limit < 1 || limit > 1000 {
		return nil, 0, errors.New("s3blob: invalid multipart marker or page size")
	}
	core := minio.Core{Client: b.client}
	page, err := core.ListObjectParts(ctx, b.bucket, name, uploadID, marker, limit)
	if err != nil {
		return nil, 0, multipartError(err)
	}
	parts = make([]MultipartPart, 0, len(page.ObjectParts))
	for _, part := range page.ObjectParts {
		parts = append(parts, MultipartPart{Number: part.PartNumber, ETag: part.ETag, Size: part.Size})
	}
	if page.IsTruncated {
		if page.NextPartNumberMarker <= marker {
			return nil, 0, errors.New("s3blob: multipart marker did not advance")
		}
		next = page.NextPartNumberMarker
	}
	return parts, next, nil
}

// CompleteMultipartUpload 按分片号合并对象。ifAbsent 要求存储支持条件写入。
// 如果完成请求的响应丢失，可用调用方独占的 key 和 Stat 核验最终对象。
func (b *Bucket) CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []MultipartPart, ifAbsent bool) error {
	name, err := b.multipartObject(key, uploadID)
	if err != nil {
		return err
	}
	if len(parts) == 0 || len(parts) > maxMultipartParts {
		return errors.New("s3blob: invalid number of multipart parts")
	}
	ordered := make([]minio.CompletePart, 0, len(parts))
	seen := make(map[int]struct{}, len(parts))
	for _, part := range parts {
		if part.Number < 1 || part.Number > maxMultipartParts || part.ETag == "" {
			return errors.New("s3blob: invalid multipart part")
		}
		if _, ok := seen[part.Number]; ok {
			return errors.New("s3blob: duplicate part number")
		}
		seen[part.Number] = struct{}{}
		ordered = append(ordered, minio.CompletePart{PartNumber: part.Number, ETag: part.ETag})
	}
	slices.SortFunc(ordered, func(a, b minio.CompletePart) int { return a.PartNumber - b.PartNumber })
	var opts minio.PutObjectOptions
	if ifAbsent {
		opts.SetMatchETagExcept("*")
	}
	core := minio.Core{Client: b.client}
	_, err = core.CompleteMultipartUpload(ctx, b.bucket, name, uploadID, ordered, opts)
	return multipartError(err)
}

// AbortMultipartUpload 取消未完成的上传。会话已不存在时返回 nil。
func (b *Bucket) AbortMultipartUpload(ctx context.Context, key, uploadID string) error {
	name, err := b.multipartObject(key, uploadID)
	if err != nil {
		return err
	}
	core := minio.Core{Client: b.client}
	err = multipartError(core.AbortMultipartUpload(ctx, b.bucket, name, uploadID))
	if errors.Is(err, ErrMultipartNotFound) {
		return nil
	}
	return err
}

func (b *Bucket) multipartObject(key, uploadID string) (string, error) {
	name, err := b.object(key)
	if err != nil {
		return "", err
	}
	if uploadID == "" {
		return "", errors.New("s3blob: upload ID is required")
	}
	return name, nil
}

func multipartError(err error) error {
	if minio.ToErrorResponse(err).Code == "NoSuchUpload" {
		return ErrMultipartNotFound
	}
	return mapErr(err)
}
