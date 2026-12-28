package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// B2 is a minimal S3-compatible client for Backblaze B2 (SigV4, stdlib only).
type B2 struct {
	keyID, appKey, bucket, endpoint, region string
	client                                  *http.Client
}

func NewB2(keyID, appKey, bucket, endpoint, region string) (*B2, error) {
	if keyID == "" || appKey == "" {
		return nil, fmt.Errorf("B2_KEY_ID and B2_APPLICATION_KEY are required")
	}
	return &B2{keyID, appKey, bucket, endpoint, region,
		&http.Client{Timeout: 120 * time.Second}}, nil
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// uriEncode encodes per SigV4 rules (unreserved chars stay, space is %20).
func uriEncode(s string) string {
	var sb strings.Builder
	for _, c := range []byte(s) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			sb.WriteByte(c)
		} else {
			fmt.Fprintf(&sb, "%%%02X", c)
		}
	}
	return sb.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := append([]string{}, q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, uriEncode(k)+"="+uriEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func (b *B2) do(ctx context.Context, method, key string, body []byte, contentType string) error {
	return b.doCache(ctx, method, key, body, contentType, "public, max-age=31536000, immutable")
}

func (b *B2) doCache(ctx context.Context, method, key string, body []byte, contentType, cacheControl string) error {
	_, err := b.doQueryCache(ctx, method, key, nil, body, contentType, cacheControl)
	return err
}

func (b *B2) doQuery(ctx context.Context, method, key string, query url.Values, body []byte, contentType string) ([]byte, error) {
	return b.doQueryCache(ctx, method, key, query, body, contentType, "public, max-age=31536000, immutable")
}

func (b *B2) doQueryCache(ctx context.Context, method, key string, query url.Values, body []byte, contentType, cacheControl string) ([]byte, error) {
	return b.doExtra(ctx, method, key, query, body, contentType, cacheControl, nil)
}

func (b *B2) doExtra(ctx context.Context, method, key string, query url.Values, body []byte, contentType, cacheControl string, extra map[string]string) ([]byte, error) {
	host := b.bucket + "." + b.endpoint
	reqURL := "https://" + host + "/" + key
	if len(query) > 0 {
		reqURL += "?" + canonicalQuery(query)
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, reader)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHashBytes := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(payloadHashBytes[:])

	req.Header.Set("Host", host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalHeaders := "host:" + host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Cache-Control", cacheControl)
		canonicalHeaders = "cache-control:" + cacheControl + "\n" +
			"content-type:" + contentType + "\n" + canonicalHeaders
		signedHeaders = "cache-control;content-type;" + signedHeaders
	}
	if len(extra) > 0 {
		keys := make([]string, 0, len(extra))
		for k := range extra { keys = append(keys, k) }
		sort.Strings(keys)
		var eh, names strings.Builder
		for _, k := range keys {
			req.Header.Set(k, extra[k])
			eh.WriteString(strings.ToLower(k) + ":" + extra[k] + "\n")
			names.WriteString(strings.ToLower(k) + ";")
		}
		canonicalHeaders = eh.String() + canonicalHeaders
		signedHeaders = names.String() + signedHeaders
	}
	canonicalRequest := strings.Join([]string{
		method, "/" + key, canonicalQuery(query), canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")
	scope := dateStamp + "/" + b.region + "/s3/aws4_request"
	crHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(crHash[:])
	kDate := hmacSHA256([]byte("AWS4"+b.appKey), dateStamp)
	kRegion := hmacSHA256(kDate, b.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+b.keyID+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)
	if body != nil {
		req.ContentLength = int64(len(body))
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("b2 %s %s: status %d: %s", method, key, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

func (b *B2) Put(ctx context.Context, key string, data []byte, contentType string) error {
	return b.do(ctx, http.MethodPut, key, data, contentType)
}

// PutMutable stores an object whose name stays fixed while content may
// change (bucket-root files), so it gets a short cache lifetime.
func (b *B2) PutMutable(ctx context.Context, key string, data []byte, contentType string) error {
	return b.doCache(ctx, http.MethodPut, key, data, contentType, "public, max-age=3600")
}

func (b *B2) Delete(ctx context.Context, key string) error {
	return b.do(ctx, http.MethodDelete, key, nil, "")
}

// BucketObject is one object in the bucket listing.
type BucketObject struct {
	Name         string
	Size         int64
	LastModified time.Time
}

type listObjectsResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string    `xml:"Key"`
		Size         int64     `xml:"Size"`
		LastModified time.Time `xml:"LastModified"`
	} `xml:"Contents"`
}

// List returns every object in the bucket, following ListObjectsV2 pagination.
func (b *B2) List(ctx context.Context) ([]BucketObject, error) {
	var out []BucketObject
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "max-keys": {"1000"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		body, err := b.doQuery(ctx, http.MethodGet, "", q, nil, "")
		if err != nil {
			return nil, err
		}
		var res listObjectsResult
		if err := xml.Unmarshal(body, &res); err != nil {
			return nil, fmt.Errorf("b2 list parse: %w", err)
		}
		for _, c := range res.Contents {
			out = append(out, BucketObject{Name: c.Key, Size: c.Size, LastModified: c.LastModified})
		}
		if !res.IsTruncated || res.NextContinuationToken == "" {
			return out, nil
		}
		token = res.NextContinuationToken
	}
}

// CopyMutable copies an object within the bucket (S3 CopyObject) with
// replaced metadata: mutable cache lifetime and the given content type.
func (b *B2) CopyMutable(ctx context.Context, srcKey, dstKey, contentType string) error {
	extra := map[string]string{
		"X-Amz-Copy-Source":        "/" + b.bucket + "/" + srcKey,
		"X-Amz-Metadata-Directive": "REPLACE",
	}
	_, err := b.doExtra(ctx, http.MethodPut, dstKey, nil, nil, contentType, "public, max-age=3600", extra)
	return err
}
