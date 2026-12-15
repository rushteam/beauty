package s3blob_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rushteam/beauty/contrib/s3blob"
	"github.com/rushteam/beauty/pkg/store/blob"
)

func TestMultipartUpload(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t, fakeS3(t, "test"), "tenant")
	const key = "docs/a b"
	id, err := b.CreateMultipartUpload(ctx, key, &blob.PutOptions{ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatal(err)
	}

	parts := make([]s3blob.MultipartPart, 0, 2)
	var size int64
	for i, body := range []string{strings.Repeat("a", 5<<20), "end"} {
		length := int64(len(body))
		size += length
		u, headers, err := b.PresignedUploadPartURL(ctx, key, id, i+1, time.Minute, &s3blob.PresignedPartOptions{ContentLength: &length})
		if err != nil {
			t.Fatal(err)
		}
		if u.Path != "/test/tenant/"+key || u.Query().Get("uploadId") != id ||
			u.Query().Get("X-Amz-SignedHeaders") != "content-length;host" || headers.Get("Content-Length") == "" {
			t.Fatalf("part presign = %v, %v", u, headers)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		etag := resp.Header.Get("ETag")
		if resp.StatusCode != http.StatusOK || etag == "" {
			t.Fatalf("part %d: status %d, ETag %q", i+1, resp.StatusCode, etag)
		}
		parts = append(parts, s3blob.MultipartPart{Number: i + 1, ETag: etag})
	}
	listed, next, err := b.ListMultipartParts(ctx, key, id, 0, 10)
	if err != nil || next != 0 || len(listed) != 2 || listed[0].Size != 5<<20 || listed[1].Size != 3 {
		t.Fatalf("list parts = %+v, %d, %v", listed, next, err)
	}
	if err := b.CompleteMultipartUpload(ctx, key, id, []s3blob.MultipartPart{parts[1], parts[0]}, false); err != nil {
		t.Fatal(err)
	}
	attrs, err := b.Stat(ctx, key)
	if err != nil || attrs.Size != size || attrs.ContentType != "application/octet-stream" {
		t.Fatalf("stat = %+v, %v", attrs, err)
	}

	const abandoned = "abandoned"
	id, err = b.CreateMultipartUpload(ctx, abandoned, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.AbortMultipartUpload(ctx, abandoned, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := b.ListMultipartParts(ctx, abandoned, id, 0, 10); !errors.Is(err, s3blob.ErrMultipartNotFound) {
		t.Fatalf("list aborted upload = %v", err)
	}
}

func TestConditionalPutSigned(t *testing.T) {
	b := newBucket(t, "localhost:9000", "")
	u, headers, err := b.PresignedPutURL(context.Background(), "a", time.Minute, &s3blob.PresignedPutOptions{IfAbsent: true})
	if err != nil || headers.Get("If-None-Match") != "*" || u.Query().Get("X-Amz-SignedHeaders") != "host;if-none-match" {
		t.Fatalf("conditional put = %v, %v, %v", u, headers, err)
	}
}
