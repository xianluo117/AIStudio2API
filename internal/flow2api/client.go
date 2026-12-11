// Package flow2api connects the gateway to a trusted, private Flow2API service.
package flow2api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	adminBodyLimit  = 1 << 20
	cookieJSONLimit = 524288 // Flow2API 的管理接口输入上限。
	connectPath     = "/api/tokens/connect-verified"
)

var (
	// ErrIdentityVerificationUnavailable 表示对端未提供可原子核对身份的管理接口。
	ErrIdentityVerificationUnavailable = errors.New("Flow2API does not support verified account connection")
	// ErrIdentityMismatch 表示未收到与预期邮箱一致的已验证身份。
	ErrIdentityMismatch = errors.New("Flow2API did not verify the expected account identity")
)

var basePathPattern = regexp.MustCompile(`^(?:/[A-Za-z0-9_~-]+)*$`)

// Account 只暴露 Flow2API 的非凭据账号信息；Credits 缺失时为 nil。
type Account struct {
	ID      int64  `json:"id"`
	Email   string `json:"email"`
	Credits *int   `json:"credits"`
}

// Client 的地址和凭据仅能由本服务管理员配置，不能来自公开 API 请求。
type Client struct {
	base          url.URL
	businessKey   string
	adminUsername string
	adminPassword string
	http          *http.Client
}

// New 校验配置，不连接服务，也不读取环境代理。
func New(baseURL, businessKey, adminUsername, adminPassword string) (*Client, error) {
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" || base.User != nil || base.Opaque != "" || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || base.RawPath != "" {
		return nil, errors.New("invalid Flow2API base URL")
	}
	if base.Scheme == "http" && !net.ParseIP(base.Hostname()).IsLoopback() {
		return nil, errors.New("Flow2API requires HTTPS outside an IP loopback address")
	}
	base.Path = strings.TrimRight(base.Path, "/")
	if !basePathPattern.MatchString(base.Path) {
		return nil, errors.New("invalid Flow2API base URL path")
	}
	businessKey = strings.TrimSpace(businessKey)
	adminUsername = strings.TrimSpace(adminUsername)
	if !validSecret(businessKey) || !validSecret(adminUsername) || !validSecret(adminPassword) {
		return nil, errors.New("Flow2API business key and admin credentials are required")
	}
	return &Client{
		base: *base, businessKey: businessKey, adminUsername: adminUsername, adminPassword: adminPassword,
		http: &http.Client{
			// 不复用连接，避免传输层在复用连接失效时重发请求。
			Transport: &http.Transport{
				DisableKeepAlives: true, TLSHandshakeTimeout: 10 * time.Second,
				TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       6 * time.Minute,
		},
	}, nil
}

func validSecret(value string) bool {
	return strings.TrimSpace(value) != "" && strings.IndexFunc(value, unicode.IsControl) < 0
}

func normalizeEmail(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	addr, err := mail.ParseAddress(email)
	_, domain, hasDomain := strings.Cut(email, "@")
	if err != nil || addr.Address != email || !hasDomain || !strings.Contains(domain, ".") || domain == "flow.local" || len(email) > 254 {
		return ""
	}
	return email
}

// Connect 仅使用具备身份核对和保存契约的私有端点；不回退到原生的不安全导入接口。
func (c *Client) Connect(ctx context.Context, email, cookieJSON string) (Account, error) {
	email = normalizeEmail(email)
	if email == "" {
		return Account{}, ErrIdentityMismatch
	}
	cookieJSON = strings.TrimSpace(cookieJSON)
	if len(cookieJSON) == 0 || len(cookieJSON) > cookieJSONLimit || (cookieJSON[0] != '[' && cookieJSON[0] != '{') || !json.Valid([]byte(cookieJSON)) {
		return Account{}, errors.New("invalid Flow browser session")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	token, err := c.adminLogin(ctx)
	if err != nil {
		return Account{}, err
	}
	defer c.adminLogout(ctx, token)
	var result struct {
		Success bool    `json:"success"`
		Token   Account `json:"token"`
	}
	if err := c.json(ctx, http.MethodPost, connectPath, "verified connection", token, map[string]string{"expected_email": email, "google_cookies": cookieJSON}, &result, adminBodyLimit); err != nil {
		var upstream *upstreamError
		if errors.As(err, &upstream) {
			if upstream.status == http.StatusNotFound || upstream.status == http.StatusMethodNotAllowed {
				return Account{}, ErrIdentityVerificationUnavailable
			}
			if upstream.status == http.StatusConflict {
				return Account{}, ErrIdentityMismatch
			}
		}
		return Account{}, err
	}
	if !result.Success || result.Token.ID <= 0 || normalizeEmail(result.Token.Email) != email {
		return Account{}, ErrIdentityMismatch
	}
	result.Token.Email = email
	return result.Token, nil
}

type upstreamError struct {
	operation string
	status    int
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("Flow2API %s returned HTTP %d", e.operation, e.status)
}

func (e *upstreamError) HTTPStatus() int {
	switch e.status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return e.status
	default:
		return http.StatusBadGateway
	}
}

func (c *Client) endpoint(path string) url.URL {
	target := c.base
	target.Path += path
	return target
}

// request 从不输出对端正文、目标 URL 或网络库的错误字符串，以免泄露会话或签名链接。
func (c *Client) request(ctx context.Context, method string, target url.URL, operation, token string, payload []byte, limit int64) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, fmt.Errorf("cannot construct Flow2API %s request", operation)
	}
	req.GetBody = nil
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("Flow2API %s request failed", operation)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &upstreamError{operation: operation, status: res.StatusCode}
	}
	if res.ContentLength > limit {
		return nil, fmt.Errorf("Flow2API %s response is too large", operation)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cannot read Flow2API %s response", operation)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("Flow2API %s response is too large", operation)
	}
	return data, nil
}

func (c *Client) json(ctx context.Context, method, path, operation, token string, in, out any, limit int64) error {
	var payload []byte
	if in != nil {
		var err error
		payload, err = json.Marshal(in)
		if err != nil {
			return fmt.Errorf("cannot encode Flow2API %s request", operation)
		}
	}
	data, err := c.request(ctx, method, c.endpoint(path), operation, token, payload, limit)
	if err != nil {
		return err
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		return fmt.Errorf("invalid Flow2API %s response", operation)
	}
	return nil
}
