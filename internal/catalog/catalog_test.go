package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func mock(f roundTrip) Client                                         { return Client{"books.test", &http.Client{Transport: f}} }
func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), ContentLength: int64(len(body))}
}
func fixed(status int, body string) Client {
	return mock(func(*http.Request) (*http.Response, error) { return reply(status, body), nil })
}

var auth = Session{"42", "synthetic"}

func checkAuth(t *testing.T, r *http.Request, want Session) {
	t.Helper()
	cookie := ""
	if want.ID != "" {
		cookie = "remix_userid=" + want.ID + "; remix_userkey=" + want.Key
	}
	if r.Header.Get("Cookie") != cookie || r.Header.Get("remix-userid") != want.ID || r.Header.Get("remix-userkey") != want.Key {
		t.Fatal("凭据范围错误")
	}
}

func TestLogin(t *testing.T) {
	c := mock(func(r *http.Request) (*http.Response, error) {
		checkAuth(t, r, Session{})
		if r.URL.String() != "https://books.test/eapi/user/login" || r.Method != "POST" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.FormValue("email") != "a+b@test" || r.FormValue("password") != " &+" {
			t.Fatal("登录表单错误")
		}
		return reply(200, `{"success":1,"user":{"id":9007199254740993,"remix_userkey":"","remix_user_key":"synthetic"}}`), nil
	})
	s, err := c.Login(t.Context(), " a+b@test ", " &+")
	if err != nil || s.ID != "9007199254740993" || s.Key != auth.Key {
		t.Fatal(err)
	}
	data, err := json.Marshal(s)
	if err != nil || string(data) != "{}" || strings.Contains(fmt.Sprintf("%+v %#v", s, s), s.Key) {
		t.Fatal("会话泄露")
	}
	calls := 0
	c = mock(func(*http.Request) (*http.Response, error) {
		calls++
		r := reply(307, "")
		r.Header.Set("Location", "https://other.test/")
		return r, nil
	})
	if _, err := c.Login(t.Context(), "a", "b"); err == nil || calls != 1 {
		t.Fatal("登录不应重发")
	}
}

func TestList(t *testing.T) {
	for _, tt := range []struct {
		kind, path string
		s          Session
		more       bool
	}{
		{"search", "book/search", Session{}, true}, {"popular", "book/most-popular", Session{}, false},
		{"recommended", "user/book/recommended", auth, false}, {"saved", "user/book/saved?page=2&limit=50", auth, true},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			c := mock(func(r *http.Request) (*http.Response, error) {
				checkAuth(t, r, tt.s)
				if r.URL.RequestURI() != "/eapi/"+tt.path || r.Header.Get("Source") != "android" || r.Header.Get("Accept") != "application/json" || !strings.Contains(r.UserAgent(), "Chrome/131") {
					t.Fatal("请求头或路径错误")
				}
				if tt.kind == "search" {
					if r.Method != "POST" || r.FormValue("message") != "甲&乙" || r.FormValue("page") != "2" || r.FormValue("limit") != "50" || r.FormValue("languages[]") != "chinese" || r.FormValue("extensions[]") != "epub" {
						t.Fatal("搜索参数错误")
					}
				} else if r.Method != "GET" {
					t.Fatal(r.Method)
				}
				return reply(200, `{"success":"1","books":[null,{"id":"1"},{"id":"../","hash":"h"},{"id":2,"hash":"A","authors":"乙","year":2020,"extension":"EPUB","filesizeString":"1 MB","cover":"https://img.test/a"}],"pagination":{"current":"2","total_pages":3}}`), nil
			})
			p, err := c.List(t.Context(), tt.s, tt.kind, " 甲&乙 ", "Chinese", "EPUB", 2)
			want := Book{ID: "2", Hash: "A", Title: "未命名", Author: "乙", Year: "2020", Extension: "epub", Size: "1 MB", Cover: "https://img.test/a", Downloadable: true}
			if err != nil || len(p.Books) != 1 || p.Books[0] != want || p.More != tt.more {
				t.Fatalf("%+v %v", p, err)
			}
		})
	}
	for _, kind := range []string{"recommended", "saved", "other"} {
		if _, err := fixed(200, `{"success":1,"books":[]}`).List(t.Context(), Session{}, kind, "", "", "", 0); err == nil {
			t.Fatal(kind)
		}
	}
	for _, body := range []string{`{"success":1,"books":[],"pagination":{"total_pages":2}}`, `{"success":1,"books":[{"id":"2","hash":"a"}],"pagination":{"next":false,"total_pages":2}}`} {
		p, err := fixed(200, body).List(t.Context(), Session{}, "search", "x", "", "", 0)
		if err != nil || p.More || p.Books == nil {
			t.Fatal(p, err)
		}
	}
}

func TestDetail(t *testing.T) {
	b, err := fixed(200, `{"success":1,"book":{"id":1,"hash":"a","title":"A &amp; B","author":"O&#39;Neil"}}`).Detail(t.Context(), Session{}, "1", "a")
	if err != nil || b.Title != "A & B" || b.Author != "O'Neil" {
		t.Fatal("图书信息解码错误", b, err)
	}
	if !ValidRef(strings.Repeat("Z", 32), strings.Repeat("0", 64)) || ValidRef("1", "/") || ValidRef("", "h") || ValidRef("a", strings.Repeat("a", 65)) {
		t.Fatal("引用边界错误")
	}
	for _, bad := range []string{"http://img.test/a", "https://a@img.test/c", "https://img.test:8443/a", "https://img.test//x", "https://img.test/cover-not-exists.png"} {
		if cover(bad) != "" {
			t.Fatal(bad)
		}
	}
	for meta, want := range map[string]bool{`"active":1`: false, `"dl":null`: false, `"dl":"x","active":"0"`: false, `"deleted":1,"dl":"x"`: false, `"dl":"exactEnd"`: true} {
		b, err := fixed(200, `{"success":1,"book":{"id":1,"hash":"a","filesize":12,`+meta+`}}`).Detail(t.Context(), Session{}, "1", "a")
		if err != nil || b.Downloadable != want || b.Size != "12" {
			t.Fatal(meta, b, err)
		}
	}
	calls := 0
	c := mock(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return reply(400, `{"success":0,"error":"Please login"}`), nil
		}
		return reply(200, `{"success":1,"id":"1","hash":"a"}`), nil
	})
	if _, err := c.Detail(t.Context(), auth, "1", "a"); err != nil || calls != 2 {
		t.Fatal(err)
	}
}

func TestErrors(t *testing.T) {
	if _, err := fixed(200, `{"success":1,"books":[]}`).List(t.Context(), Session{}, "search", "  ", "", "", 1); err == nil {
		t.Fatal("未拒绝空搜索词")
	}
	for _, body := range []string{`{"success":0,"error":"synthetic"}`, `{"success":1}`, `{"books":[]}`, `{"success":1,"books":[]}[]`, strings.Repeat("x", maxResponse+1)} {
		if _, err := fixed(200, body).List(t.Context(), Session{}, "popular", "", "", "", 1); err == nil || strings.Contains(err.Error(), "synthetic") {
			t.Fatal(err)
		}
	}
	_, err := fixed(400, `{"success":0,"error":"Access denied"}`).List(t.Context(), Session{}, "search", "q", "", "", 1)
	if err == nil || !strings.Contains(err.Error(), "拒绝搜索") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := mock(func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic") })
	if _, err := c.Detail(ctx, auth, "1", "h"); err == nil || strings.Contains(err.Error(), "synthetic") {
		t.Fatal(err)
	}
}

func TestFile(t *testing.T) {
	const payload = "PK\x03\x04example"
	calls := 0
	c := mock(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			checkAuth(t, r, auth)
			if r.URL.Path != "/eapi/book/1/a/file" {
				t.Fatal(r.URL.Path)
			}
			res := reply(200, "\ufeff "+`{"success":1,"file":{"allowDownload":true,"downloadLink":"https://cdn.test/book?sig=synthetic"}}`)
			res.Header.Set("Content-Type", "text/html")
			return res, nil
		}
		checkAuth(t, r, Session{})
		if calls == 2 {
			if r.URL.RawQuery != "sig=synthetic" {
				t.Fatal("签名丢失")
			}
			res := reply(302, "")
			res.Header.Set("Location", "https://books.test/back")
			res.Header.Set("Set-Cookie", "other=synthetic")
			return res, nil
		}
		res := reply(200, payload)
		res.Request = r
		return res, nil
	})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(&url.URL{Scheme: "https", Host: "cdn.test"}, []*http.Cookie{{Name: "other", Value: "synthetic"}})
	c.HTTP.Jar = jar
	resp, err := c.File(t.Context(), auth, "1", "a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != payload || calls != 3 || resp.StatusCode != 200 {
		t.Fatal(err)
	}
}

func TestRejectedFiles(t *testing.T) {
	for _, tt := range []struct {
		name       string
		status     int
		body, mime string
	}{
		{"html", 200, "   <HTML>", "application/octet-stream"}, {"empty", 200, "", ""},
		{"denied", 200, `{"success":1,"file":{"allowDownload":false,"downloadLink":"/x"}}`, ""},
		{"quota", 403, `{"success":0,"error":"daily limit synthetic"}`, ""},
		{"badLink", 200, `{"success":1,"file":{"downloadLink":"http://cdn.test"}}`, ""},
		{"missing", 200, `{"success":1,"file":{}}`, ""},
		{"tooLarge", 200, "{" + strings.Repeat(" ", maxProtocol), ""},
		{"partial", 206, "PK", ""}, {"plain", 200, "error", "text/plain"}, {"malformed", 200, "oops", "application/json"},
		{"status", 400, `{"success":1,"file":{"downloadLink":"https://other.test/"}}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			c := mock(func(*http.Request) (*http.Response, error) {
				calls++
				r := reply(tt.status, tt.body)
				r.Header.Set("Content-Type", tt.mime)
				return r, nil
			})
			resp, err := c.File(t.Context(), auth, "1", "a")
			if err == nil || resp != nil || calls != 1 || strings.Contains(err.Error(), "synthetic") || tt.name == "quota" && !errors.Is(err, errQuota) {
				t.Fatal(err)
			}
		})
	}
}
func TestDirectStream(t *testing.T) {
	rest := strings.NewReader(strings.Repeat("x", maxProtocol+1))
	c := mock(func(r *http.Request) (*http.Response, error) {
		checkAuth(t, r, auth)
		res := reply(200, "")
		res.ContentLength = -1
		res.Body = io.NopCloser(io.MultiReader(strings.NewReader("P"), strings.NewReader("K"), rest))
		res.Header.Set("Content-Type", "application/octet-stream")
		res.Request = r
		return res, nil
	})
	res, err := c.File(t.Context(), auth, "1", "a")
	if err != nil {
		t.Fatal(err)
	}
	if rest.Len() != maxProtocol+1 {
		t.Error("文件流被提前读取")
	}
	checkAuth(t, res.Request, Session{})
	data, err := io.ReadAll(res.Body)
	if err != nil || len(data) != maxProtocol+3 || string(data[:2]) != "PK" {
		t.Error("文件流损坏")
	}
	if err := res.Body.Close(); err != nil {
		t.Error(err)
	}
}

func TestRedirectLimit(t *testing.T) {
	calls := 0
	c := mock(func(r *http.Request) (*http.Response, error) {
		if calls > 0 {
			checkAuth(t, r, Session{})
		}
		calls++
		res := reply(307, "")
		res.Header.Set("Location", fmt.Sprintf("/redirect/%d", calls))
		return res, nil
	})
	if _, err := c.File(t.Context(), auth, "1", "a"); err == nil || calls != maxRedirects+1 {
		t.Fatal(err, calls)
	}
	if _, err := c.File(t.Context(), Session{}, "1", "a"); !errors.Is(err, errLogin) {
		t.Fatal(err)
	}
	if _, err := c.File(t.Context(), auth, "..", "a"); !errors.Is(err, errRef) {
		t.Fatal(err)
	}
}

func TestLoginFallbackAndInvalidCredentials(t *testing.T) {
	c := mock(func(*http.Request) (*http.Response, error) {
		r := reply(200, `{"success":1}`)
		r.Header.Add("Set-Cookie", "remix_userid=42; Secure")
		r.Header.Add("Set-Cookie", "remix_user_key=synthetic; Secure")
		return r, nil
	})
	if s, err := c.Login(t.Context(), "a@test", "b"); err != nil || s != auth {
		t.Fatal("登录响应兼容失败", err)
	}
	for _, s := range []Session{{"42", ""}, {"42", "x; other=y"}, {"42", "a\nb"}, {"42", strings.Repeat("k", 1025)}} {
		if _, err := c.Detail(t.Context(), s, "1", "a"); !errors.Is(err, errLogin) {
			t.Fatal("应当拒绝无效凭据", err)
		}
	}
}

func TestQuotaAndRedirectSafety(t *testing.T) {
	c := fixed(200, `{"success":1,"file":{"allowDownload":0,"disallowDownloadMessage":"Daily download limit reached","downloadLink":"/x"}}`)
	if _, err := c.File(t.Context(), auth, "1", "a"); !errors.Is(err, errQuota) {
		t.Fatal(err)
	}
	for _, target := range []string{"", "http://cdn.test/", "https://u:p@cdn.test/book", "https://cdn.test:8443/file", "/eapi/book/1/a/file"} {
		calls := 0
		c := mock(func(*http.Request) (*http.Response, error) {
			calls++
			r := reply(302, "")
			r.Header.Set("Location", target)
			return r, nil
		})
		if _, err := c.File(t.Context(), auth, "1", "a"); err == nil || calls != 1 {
			t.Fatal("应当拒绝无效跳转", err)
		}
	}
}
