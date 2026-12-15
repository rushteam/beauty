# contrib/s3blob —— blob.Bucket 的 S3 实现(独立模块)

用 minio-go 实现 `pkg/store/blob.Bucket`,兼容 AWS S3 与各类 S3 协议存储(MinIO、Cloudflare R2、
阿里云 OSS、腾讯云 COS…)。业务只依赖 `blob.Bucket`:本地开发用 `blob.NewLocal`,上线换成 `s3blob.New`。

```bash
go get github.com/rushteam/beauty/contrib/s3blob@latest
```

```go
bucket, err := s3blob.New(s3blob.Config{
    Endpoint:  "s3.amazonaws.com", // MinIO: "minio:9000" + PathStyle: true
    Region:    "us-east-1",
    Bucket:    "my-bucket",
    AccessKey: os.Getenv("S3_AK"),
    SecretKey: os.Getenv("S3_SK"),
    UseSSL:    true,
    Prefix:    "svc-a/", // 可选:多个服务共用一个桶时按前缀隔离
})

_ = blob.PutBytes(ctx, bucket, "avatars/u1.png", data, nil) // ContentType 按扩展名/内容推断
blob.Serve(w, r, bucket, "avatars/u1.png")                   // 支持 Range / 条件请求
u, _ := bucket.PresignedGetURL(ctx, "avatars/u1.png", 10*time.Minute) // 客户端直连下载

vm, _ := jsvm.New(jsvm.WithDir("hooks"), jsvm.WithBucket(bucket)) // 脚本里 $filesystem 直接可用
```

### 客户端直传

```go
size := int64(3)
uploadURL, headers, err := bucket.PresignedPutURL(ctx, "uploads/a.txt", 5*time.Minute,
    &s3blob.PresignedPutOptions{
        ContentType:   "text/plain",
        ContentLength: &size,
        ContentMD5:    "kAFQmDzST7DWlj99KOF/cg==", // 请求体 "abc" 的 MD5（Base64）
    })
```

签发成功后，把 URL 和 `headers` 交给客户端。客户端用 `PUT` 发送原始文件字节，按返回值发送各签名头。Go 客户端通过 `http.Request.ContentLength` 设置长度，浏览器则根据请求体自动发送长度。浏览器跨域直传时，对象存储需允许客户端来源、`PUT` 和相应请求头。

`opts` 为 `nil` 时无需发送额外签名头。上传成功后，服务端可用 `bucket.Stat(ctx, key)` 核验对象是否存在及其大小。URL 在过期前可重用。设置 `IfAbsent: true` 会将 `If-None-Match: *` 签入请求，由支持条件写入的对象存储拒绝覆盖。

### 分片直传

1. 调用 `CreateMultipartUpload`，保存对象 key 和 upload ID。
2. 用 `PresignedUploadPartURL` 为单个分片签发 PUT URL。客户端发送原始分片字节和签名头，保存响应中的 ETag。浏览器跨域直传时需在桶的 CORS 设置中暴露 `ETag`。
3. 恢复时用 `ListMultipartParts` 分页查询已上传的分片。上传完毕后，服务端用分片号和 ETag 调用 `CompleteMultipartUpload`。完成响应丢失时，可用会话独占的 key 和 `Stat` 核验结果。传入 `ifAbsent=true` 需要对象存储支持条件写入。
4. 取消或超期时用 `AbortMultipartUpload` 回收分片。也可用桶生命周期规则清理未完成的分片。

持久化上传确认与回收可独立接入 [`sqldb/uploadsession`](../sqldb/README.md#上传会话)。

### 使用说明

- Metadata 走 `x-amz-meta-*`,键名大小写不敏感,读回统一小写;
- `List` 结果不含 ContentType / Metadata(S3 列举接口不返回),需要时再 `Stat`;
- 长度未知的 reader 走分片上传,minio-go 会按分片在内存中缓冲;已知长度(`bytes.Reader` 等)直接单次上传;
- 桶需事先创建;生命周期、跨域等桶级配置用 `bucket.Client()` 拿到原生客户端操作。
