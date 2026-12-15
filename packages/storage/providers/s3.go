package providers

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

// S3Provider is a pure-Go AWS SigV4 S3-compatible client (AWS S3, MinIO, Cloudflare R2, Backblaze B2).
type S3Provider struct {
	endpoint  string
	region    string
	bucket    string
	prefix    string
	accessKey string
	secretKey string
	pathStyle bool
	client    *http.Client
}

func NewS3(cfg Config) (*S3Provider, error) {
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, fmt.Errorf("s3 provider: bucket is required")
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" || strings.TrimSpace(cfg.SecretAccessKey) == "" {
		return nil, fmt.Errorf("s3 provider: access_key_id and secret_access_key are required")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	pathStyle := cfg.PathStyle
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
	} else if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	if cfg.Endpoint != "" && !cfg.PathStyle {
		// Most self-hosted MinIO / custom endpoints expect path-style unless explicitly virtual-hosted.
		pathStyle = true
	}
	return &S3Provider{
		endpoint:  endpoint,
		region:    region,
		bucket:    strings.TrimSpace(cfg.Bucket),
		prefix:    cleanKey(cfg.Prefix),
		accessKey: strings.TrimSpace(cfg.AccessKeyID),
		secretKey: strings.TrimSpace(cfg.SecretAccessKey),
		pathStyle: pathStyle,
		client:    &http.Client{Timeout: 5 * time.Minute},
	}, nil
}

func (s *S3Provider) Kind() string { return "s3" }

func (s *S3Provider) fullKey(key string) string {
	k := cleanKey(key)
	if s.prefix == "" {
		return k
	}
	if k == "" {
		return s.prefix
	}
	return s.prefix + "/" + k
}

// objectURL addresses one object. Each path segment is encoded the way SigV4
// expects (everything but A-Z a-z 0-9 - . _ ~), and RawPath carries that exact
// encoding so the bytes sent match the canonical request that was signed.
func (s *S3Provider) objectURL(key string, query url.Values) (string, error) {
	return s.buildURL(s.fullKey(key), query)
}

// bucketURL addresses the bucket itself (ListObjectsV2); the configured prefix
// goes in the "prefix" query parameter, never in the path.
func (s *S3Provider) bucketURL(query url.Values) (string, error) {
	return s.buildURL("", query)
}

func (s *S3Provider) buildURL(k string, query url.Values) (string, error) {
	u, err := url.Parse(s.endpoint)
	if err != nil {
		return "", err
	}
	var segs []string
	if s.pathStyle {
		segs = append(segs, s.bucket)
	} else {
		u.Host = s.bucket + "." + u.Host
	}
	if k != "" {
		segs = append(segs, strings.Split(k, "/")...)
	}
	raw := make([]string, len(segs))
	for i, seg := range segs {
		raw[i] = awsURIEncode(seg)
	}
	u.Path = "/" + strings.Join(segs, "/")
	u.RawPath = "/" + strings.Join(raw, "/")
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

func (s *S3Provider) doSigned(ctx context.Context, method, rawURL string, body []byte) (*http.Response, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadSum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(payloadSum[:])

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if len(body) > 0 {
		req.ContentLength = int64(len(body))
	}

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := canonicalQueryString(req.URL.Query())
	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", req.URL.Host, payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := strings.Join([]string{method, canonicalURI, canonicalQuery, canonicalHeaders, signedHeaders, payloadHash}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s", amzDate, scope, hex.EncodeToString(crSum[:]))

	kDate := hmacSHA256([]byte("AWS4"+s.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, s.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", s.accessKey, scope, signedHeaders, sig))
	return s.client.Do(req)
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsURIEncode(k)+"="+awsURIEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsURIEncode(s string) string {
	esc := url.QueryEscape(s)
	esc = strings.ReplaceAll(esc, "+", "%20")
	esc = strings.ReplaceAll(esc, "*", "%2A")
	esc = strings.ReplaceAll(esc, "%7E", "~")
	return esc
}

func (s *S3Provider) Test(ctx context.Context) error {
	q := url.Values{"list-type": {"2"}, "max-keys": {"1"}}
	if s.prefix != "" {
		q.Set("prefix", s.prefix+"/")
	}
	u, err := s.bucketURL(q)
	if err != nil {
		return err
	}
	resp, err := s.doSigned(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("s3 list failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (s *S3Provider) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	u, err := s.objectURL(key, nil)
	if err != nil {
		return err
	}
	resp, err := s.doSigned(ctx, http.MethodPut, u, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("s3 put %s failed (HTTP %d): %s", key, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (s *S3Provider) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	u, err := s.objectURL(key, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.doSigned(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("s3 get %s failed (HTTP %d): %s", key, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return resp.Body, nil
}

func (s *S3Provider) Exists(ctx context.Context, key string) (bool, error) {
	u, err := s.objectURL(key, nil)
	if err != nil {
		return false, err
	}
	resp, err := s.doSigned(ctx, http.MethodHead, u, nil)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode >= 400 {
		return false, fmt.Errorf("s3 head %s failed (HTTP %d)", key, resp.StatusCode)
	}
	return true, nil
}

type listBucketResult struct {
	Contents []struct {
		Key  string `xml:"Key"`
		Size int64  `xml:"Size"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

func (s *S3Provider) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	fullPref := s.fullKey(prefix)
	token := ""
	for {
		// Ask for URL-encoded keys: raw XML cannot carry every byte a key may hold,
		// and some S3 servers encode listings whether or not they are asked.
		q := url.Values{"list-type": {"2"}, "encoding-type": {"url"}}
		if fullPref != "" {
			q.Set("prefix", fullPref)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		u, err := s.bucketURL(q)
		if err != nil {
			return nil, err
		}
		resp, err := s.doSigned(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("s3 list failed (HTTP %d)", resp.StatusCode)
		}
		var res listBucketResult
		if err := xml.Unmarshal(body, &res); err != nil {
			return nil, err
		}
		for _, c := range res.Contents {
			k := c.Key
			if dec, err := url.QueryUnescape(k); err == nil {
				k = dec
			}
			if s.prefix != "" {
				k = strings.TrimPrefix(k, s.prefix+"/")
			}
			out = append(out, ObjectInfo{Key: k, Size: c.Size})
		}
		if !res.IsTruncated || res.NextContinuationToken == "" {
			break
		}
		token = res.NextContinuationToken
	}
	return out, nil
}

func (s *S3Provider) Delete(ctx context.Context, key string) error {
	u, err := s.objectURL(key, nil)
	if err != nil {
		return err
	}
	resp, err := s.doSigned(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("s3 delete %s failed (HTTP %d)", key, resp.StatusCode)
	}
	return nil
}
