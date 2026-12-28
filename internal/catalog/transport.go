package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	agent       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxResponse = 4 << 20
)

var (
	errNetwork = errors.New("网络连接失败，请稍后重试")
	errBusy    = errors.New("服务暂时不可用，请稍后重试")
	errExpired = errors.New("登录已过期，请重新登录")
	errQuota   = errors.New("今日下载额度已用完，请在额度重置后重试")
	errInvalid = errors.New("服务器返回的数据格式异常")
	errLarge   = errors.New("服务器返回的协议数据过大")
)

// AccountBlocked reports conditions that would also prevent subsequent downloads.
func AccountBlocked(err error) bool {
	return errors.Is(err, errQuota) || errors.Is(err, errExpired)
}

func (c Client) endpoint(path string) string { return "https://" + c.Host + "/eapi" + path }

func (c Client) request(ctx context.Context, s Session, target string, form url.Values) (*http.Response, error) {
	if c.HTTP == nil {
		return nil, errors.New("网络客户端未配置")
	}
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil || !standardHTTPS(req.URL) {
		return nil, errors.New("请求地址无效")
	}
	req.Header.Set("User-Agent", agent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Source", "android")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if s != (Session{}) {
		if !s.valid() {
			return nil, errLogin
		}
		req.Header.Set("Cookie", "remix_userid="+s.ID+"; remix_userkey="+s.Key)
		req.Header.Set("remix-userid", s.ID)
		req.Header.Set("remix-userkey", s.Key)
	}
	// Share the restricted transport, never its cookie jar or implicit redirects.
	client := *c.HTTP
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, networkError(ctx)
	}
	return resp, nil
}

func networkError(ctx context.Context) error {
	switch ctx.Err() {
	case context.Canceled:
		return errors.New("请求已取消")
	case context.DeadlineExceeded:
		return errors.New("请求超时，请重试")
	default:
		return errNetwork
	}
}

func decode(data []byte) object {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var root object
	if d.Decode(&root) != nil || len(bytes.TrimSpace(data[d.InputOffset():])) != 0 {
		return nil
	}
	return root
}

func bounded(ctx context.Context, r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, networkError(ctx)
	}
	if int64(len(data)) > limit {
		return nil, errLarge
	}
	return data, nil
}

func quota(message string) bool {
	m := strings.ToLower(message)
	return strings.Contains(m, "daily limit") || strings.Contains(m, "daily download") || strings.Contains(m, "下载额度") || strings.Contains(m, "下载上限")
}

// Map only known categories. Upstream error messages can contain credentials.
func responseError(root object, status int, path string) error {
	if field(root, "success") == "0" {
		m := strings.ToLower(field(root, "error"))
		switch {
		case quota(m):
			return errQuota
		case path == "/book/search" && (m == "access denied" || m == "拒绝访问"):
			return errors.New("图书服务拒绝搜索")
		case strings.Contains(m, "incorrect email or password"):
			return errors.New("邮箱或密码错误")
		case strings.Contains(m, "authorization failed"):
			return errors.New("登录被拒绝，请检查账号信息")
		case strings.Contains(m, "invalid credentials"), strings.Contains(m, "please login"), strings.Contains(m, "session expired"), strings.Contains(m, "not authorized"):
			if path == "/user/login" {
				return errors.New("邮箱或密码错误")
			}
			return errExpired
		}
	}
	switch status {
	case 502, 503, 504:
		return errBusy
	case 401, 403, 513, 517:
		return errors.New("访问被拒绝，请检查网络或更换域名")
	case 429:
		return errors.New("请求过于频繁，请稍后重试")
	}
	if status < 200 || status >= 300 || field(root, "success") == "0" {
		return errors.New("服务器拒绝了请求")
	}
	if field(root, "success") != "1" {
		return errInvalid
	}
	return nil
}

func (c Client) api(ctx context.Context, s Session, path string, form url.Values) (object, map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	expiredRetried := false
	for retries := 0; ; {
		root, cookies, err := c.once(ctx, s, path, form)
		if err == nil || path == "/user/login" {
			return root, cookies, err
		}
		if err == errExpired && s.valid() && !expiredRetried {
			expiredRetried = true
			continue
		}
		if (err != errBusy && err != errNetwork) || retries >= 3 {
			return nil, nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, networkError(ctx)
		case <-time.After(time.Second << retries):
			retries++
		}
	}
}

func (c Client) once(ctx context.Context, s Session, path string, form url.Values) (object, map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	resp, err := c.request(ctx, s, c.endpoint(path), form)
	if err != nil {
		return nil, nil, err
	}
	data, err := bounded(ctx, resp.Body, maxResponse)
	if closeErr := resp.Body.Close(); err == nil && closeErr != nil {
		return nil, nil, errNetwork
	}
	if err != nil {
		return nil, nil, err
	}
	root := decode(data)
	if err := responseError(root, resp.StatusCode, path); err != nil {
		return nil, nil, err
	}
	var cookies map[string]string
	if path == "/user/login" {
		cookies = make(map[string]string)
		for _, cookie := range resp.Cookies() {
			cookies[cookie.Name] = cookie.Value
		}
	}
	return root, cookies, nil
}
