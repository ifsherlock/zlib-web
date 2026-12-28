package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"zhishi/web/internal/catalog"
)

const (
	testHost       = "books.test"
	accessPassword = "local-test-password"
	accessBody     = `{"password":"` + accessPassword + `"}`
	accountBody    = `{"email":"reader@example.test","password":"sample-password"}`
	importBody     = `{"cookie":"remix_userid=202; remix_userkey=sample-import-key"}`
	downloadBody   = `{"id":"17","hash":"aB3"}`
)

var (
	emailSession    = catalog.Session{ID: "101", Key: "sample-login-key"}
	importedSession = catalog.Session{ID: "202", Key: "sample-import-key"}
	exampleBook     = catalog.Book{ID: "17", Hash: "aB3", Title: "测试书", Extension: "epub", Downloadable: true}
)

// Only the upstream book service is replaced. Routes, settings and queue are real.
type mockSource struct {
	list func(catalog.Session, string, string, string, string, int) (catalog.Page, error)
	file func(context.Context, catalog.Session, string, string) (*http.Response, error)
}

var _ bookSource = (*mockSource)(nil)

func (*mockSource) Login(_ context.Context, email, password string) (catalog.Session, error) {
	if email != "reader@example.test" || password != "sample-password" {
		return catalog.Session{}, errors.New("测试账号或密码错误")
	}
	return emailSession, nil
}

func (*mockSource) ImportCookie(_ context.Context, value string) (catalog.Session, error) {
	if value != "remix_userid=202; remix_userkey=sample-import-key" {
		return catalog.Session{}, errors.New("测试会话无效")
	}
	return importedSession, nil
}

func (m *mockSource) List(_ context.Context, s catalog.Session, kind, q, lang, ext string, page int) (catalog.Page, error) {
	if m.list == nil {
		return catalog.Page{}, errors.New("没有预期的列表请求")
	}
	return m.list(s, kind, q, lang, ext, page)
}

func (*mockSource) Detail(_ context.Context, s catalog.Session, id, hash string) (catalog.Book, error) {
	if s != (catalog.Session{}) && s != emailSession && s != importedSession {
		return catalog.Book{}, errors.New("测试会话不匹配")
	}
	book := exampleBook
	if id == "18" {
		book.ID = id
		book.Downloadable = false
	}
	if id != book.ID || hash != book.Hash {
		return catalog.Book{}, errors.New("图书不存在")
	}
	return book, nil
}

func (m *mockSource) File(ctx context.Context, s catalog.Session, id, hash string) (*http.Response, error) {
	if m.file == nil {
		return nil, errors.New("没有预期的文件请求")
	}
	return m.file(ctx, s, id, hash)
}

type testSite struct {
	app         *app
	source      *mockSource
	handler     http.Handler
	books, data string
	access      *http.Cookie
}

func newSite(t *testing.T) *testSite {
	t.Helper()
	site := &testSite{books: t.TempDir(), data: t.TempDir(), source: &mockSource{}}
	site.start(t)
	return site
}

func (s *testSite) start(t *testing.T) {
	t.Helper()
	root, err := os.OpenRoot(s.books)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	store, err := settingsStore(s.data, accessPassword, testHost)
	if err != nil {
		t.Fatal(err)
	}
	prefs, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	static, err := fs.Sub(resources, "static")
	if err != nil {
		t.Fatal(err)
	}
	s.app = newApp(func(string) bookSource { return s.source }, newDownloads(root), store, prefs, accessPassword)
	s.handler = s.app.routes(static)
}

func (s *testSite) call(t *testing.T, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Book-Host", s.app.current().Host)
	if s.access != nil {
		req.AddCookie(s.access)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, status)
	}
	if strings.HasPrefix(path, "/api/") {
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("接口响应允许缓存")
		}
		for _, private := range []string{accessPassword, "sample-password", emailSession.Key, importedSession.Key, s.data, s.books} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("响应包含敏感信息")
			}
		}
		if status >= 400 {
			problem := readJSON[map[string]string](t, w)
			if problem["error"] == "" {
				t.Fatal("缺少错误提示")
			}
		}
	}
	return w
}
func readJSON[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func (s *testSite) unlock(t *testing.T) {
	t.Helper()
	w := s.call(t, "POST", "/api/access", accessBody, 204)
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != cookieName || cookies[0].Value == "" {
		t.Fatal("未签发访问凭据")
	}
	s.access = cookies[0]
}

func TestAccess(t *testing.T) {
	s := newSite(t)
	if w := s.call(t, "GET", "/healthz", "", 200); w.Body.String() != "ok\n" {
		t.Fatal("健康检查响应异常")
	}
	home := s.call(t, "GET", "/", "", 200)
	if home.Body.Len() == 0 || home.Header().Get("X-Content-Type-Options") != "nosniff" || home.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(home.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal("主页或安全响应头异常")
	}
	for _, route := range []string{
		"GET /api/settings", "PUT /api/settings/folder", "GET /api/folders",
		"POST /api/account", "DELETE /api/account", "GET /api/books", "GET /api/books/17/aB3",
		"GET /api/downloads", "POST /api/downloads",
	} {
		method, path, _ := strings.Cut(route, " ")
		s.call(t, method, path, "", 401)
	}
	s.access = &http.Cookie{Name: cookieName, Value: "invalid"}
	s.call(t, "GET", "/api/settings", "", 401)
	if w := s.call(t, "POST", "/api/access", `{"password":"wrong"}`, 401); len(w.Result().Cookies()) != 0 {
		t.Fatal("错误密码获得访问凭据")
	}
	for _, body := range []string{"{", accessBody + " {}", `{"password":"x","extra":true}`, `{"password":"` + strings.Repeat("x", 16<<10) + `"}`} {
		s.call(t, "POST", "/api/access", body, 400)
	}
	s.unlock(t)
	c := s.access
	if !c.HttpOnly || c.Path != "/" || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 7*24*3600 {
		t.Fatal("访问凭据属性错误")
	}
	s.call(t, "GET", "/api/settings", "", 200)
	for _, target := range []string{"https://example.test/api/access", "/api/access"} {
		r := httptest.NewRequest("POST", target, strings.NewReader(accessBody))
		if r.TLS == nil {
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		if cookies := w.Result().Cookies(); w.Code != 204 || len(cookies) != 1 || !cookies[0].Secure {
			t.Fatal("安全连接未设置 Secure")
		}
	}
	r := httptest.NewRequest("PUT", "/api/settings/folder", strings.NewReader(`{"folder":"other"}`))
	r.AddCookie(c)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	if w.Code != 403 || s.app.current().Folder != "" {
		t.Fatal("跨站修改未阻止")
	}
	out := s.call(t, "POST", "/api/access/logout", "", 204).Result().Cookies()
	if len(out) != 1 || out[0].Name != cookieName || out[0].MaxAge >= 0 || out[0].Value != "" {
		t.Fatal("退出后访问凭据未清空")
	}
	s.access = nil
	s.call(t, "GET", "/api/settings", "", 401)
}

func TestBooksAndEnqueue(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	calls := 0
	s.source.list = func(session catalog.Session, kind, q, lang, ext string, page int) (catalog.Page, error) {
		calls++
		switch kind {
		case "popular":
			if session != (catalog.Session{}) {
				t.Fatal("匿名热门附带了会话")
			}
		case "search":
			if session != emailSession || q != "甲&乙" || lang != "chinese" || ext != "epub" || page != 3 {
				t.Fatal("搜索参数或会话不匹配")
			}
		default:
			return catalog.Page{}, errors.New("列表不可用")
		}
		return catalog.Page{Books: []catalog.Book{exampleBook}, More: true}, nil
	}
	s.call(t, "GET", "/api/books", "", 200)
	detail := s.call(t, "GET", "/api/books/17/aB3", "", 200)
	if readJSON[catalog.Book](t, detail) != exampleBook {
		t.Fatal("详情响应不匹配")
	}
	s.call(t, "GET", "/api/books/17/bad", "", 422)
	s.call(t, "POST", "/api/downloads", downloadBody, 403)
	s.call(t, "POST", "/api/account", accountBody, 200)
	w := s.call(t, "GET", "/api/books?kind=search&q="+url.QueryEscape("甲&乙")+"&language=chinese&extension=epub&page=3", "", 200)
	p := readJSON[catalog.Page](t, w)
	if !p.More || !slices.Equal(p.Books, []catalog.Book{exampleBook}) {
		t.Fatal("列表或分页信息丢失")
	}
	s.call(t, "GET", "/api/books?kind=missing", "", 422)
	for _, query := range []string{"page=10001", "q=" + strings.Repeat("a", 501), "language=" + strings.Repeat("x", 51), "extension=" + strings.Repeat("y", 21)} {
		s.call(t, "GET", "/api/books?"+query, "", 400)
	}
	if calls != 3 {
		t.Fatal("超长条件到达图书服务")
	}
	for _, body := range []string{`{"id":"..","hash":"aB3"}`, `{"id":"17","hash":"a/b"}`, `{"id":"17","hash":"aB3","folder":"other"}`} {
		s.call(t, "POST", "/api/downloads", body, 400)
	}
	s.call(t, "POST", "/api/downloads", `{"id":"18","hash":"aB3"}`, 422)
	s.call(t, "POST", "/api/downloads", `{"id":"17","hash":"bad"}`, 422)
	if got := s.call(t, "GET", "/api/downloads", "", 200); strings.TrimSpace(got.Body.String()) != "[]" {
		t.Fatal("无效请求创建了任务")
	}
	first := readJSON[downloadTask](t, s.call(t, "POST", "/api/downloads", downloadBody, 202))
	second := readJSON[downloadTask](t, s.call(t, "POST", "/api/downloads", downloadBody, 202))
	if first.ID == "" || first != second || first.Status != "queued" || first.Book != exampleBook || len(s.app.queue.snapshot()) != 1 {
		t.Fatal("待下载任务没有正确去重")
	}
}

func TestSettingsPersistence(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	s.call(t, "POST", "/api/account", accountBody, 200)
	s.call(t, "PUT", "/api/settings/folder", `{"folder":"  中文/新书  "}`, 200)
	s.call(t, "POST", "/api/account", `{"cookie":"invalid"}`, 422)
	s.call(t, "POST", "/api/account", `{"email":"unknown"}`, 422)
	if s.app.current().session() != emailSession {
		t.Fatal("失败登录改变了已有会话")
	}
	s.call(t, "POST", "/api/account", importBody, 200)
	path := filepath.Join(s.data, "settings.bin")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"中文/新书", importedSession.Key, accessPassword, "sample-password"} {
		if bytes.Contains(raw, []byte(v)) {
			t.Fatal("配置包含明文")
		}
	}
	for _, key := range [][2]string{{"different-password", testHost}, {accessPassword, "different.test"}} {
		other, err := settingsStore(s.data, key[0], key[1])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.load(); err == nil {
			t.Fatal("配置未绑定访问密码和镜像")
		}
	}
	s.start(t)
	s.call(t, "GET", "/api/settings", "", 401)
	s.unlock(t)
	w := s.call(t, "GET", "/api/settings", "", 200)
	type settings struct {
		Host, Folder string
		LoggedIn     bool
	}
	if readJSON[settings](t, w) != (settings{testHost, "中文/新书", true}) || s.app.current().session() != importedSession {
		t.Fatal("重启后未正确恢复设置与导入的会话")
	}
	s.call(t, "DELETE", "/api/account", "", 200)
	prefs, err := s.app.store.load()
	if err != nil || prefs.Folder != "中文/新书" || prefs.Host != testHost || len(prefs.Accounts) != 0 {
		t.Fatal("退出后会话未清除或目录丢失", err)
	}
	s.call(t, "POST", "/api/downloads", downloadBody, 403)
	if err := os.WriteFile(path, []byte("damaged settings"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.app.store.load(); err == nil {
		t.Fatal("损坏配置被当作有效设置")
	}
}

func TestFailedSavePreservesPreferences(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	// A directory at the destination makes the final rename fail even as root.
	if err := os.Mkdir(filepath.Join(s.data, "settings.bin"), 0700); err != nil {
		t.Fatal(err)
	}
	s.call(t, "POST", "/api/account", accountBody, 500)
	if !reflect.DeepEqual(s.app.current(), preferences{Host: testHost}) {
		t.Fatal("保存失败仍更新了内存设置")
	}
	if entries, err := os.ReadDir(s.data); err != nil || len(entries) != 1 {
		t.Fatal("残留临时配置", err)
	}
}

func TestFolderScope(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	for _, folder := range []string{"Z", "A", "中文/图书", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(s.books, folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.books, "book.epub"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string][]string{"": {"A", "Z", "中文"}, "中文": {"图书"}} {
		w := s.call(t, "GET", "/api/folders?folder="+url.QueryEscape(dir), "", 200)
		if got := readJSON[[]string](t, w); !slices.Equal(got, want) {
			t.Fatalf("目录列表 %q, want %q", got, want)
		}
	}
	s.call(t, "PUT", "/api/settings/folder", `{"folder":"中文/图书"}`, 200)
	for _, folder := range []string{".", "..", "../escape", "A/../Z", "/absolute", "C:/escape", `..\escape`, "A//B", "A/.hidden", "A/ bad", "A/bad.", "bad\x00name", "book.epub", strings.Repeat("x", 181), strings.Repeat("abc/", 130) + "end"} {
		body, err := json.Marshal(map[string]string{"folder": folder})
		if err != nil {
			t.Fatal(err)
		}
		s.call(t, "PUT", "/api/settings/folder", string(body), 400)
		s.call(t, "GET", "/api/folders?folder="+url.QueryEscape(folder), "", 400)
	}
	prefs, err := s.app.store.load()
	if err != nil || prefs.Folder != "中文/图书" || !reflect.DeepEqual(prefs, s.app.current()) {
		t.Fatal("非法目录改变了配置", err)
	}
	s.call(t, "PUT", "/api/settings/folder", `{"folder":""}`, 200)
	if s.app.current().Folder != "" {
		t.Fatal("未切回根目录")
	}
}

func TestOutsideFolderLink(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	outside := filepath.Join(filepath.Dir(s.books), "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(s.books, "link")); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
		// Directory junctions exercise the same root boundary without Developer Mode.
		junction := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", "mklink", "/J", "link", `..\outside`)
		junction.Dir = s.books
		if err := junction.Run(); err != nil {
			t.Fatal("创建测试目录联接失败", err)
		}
	}
	info, err := os.Stat(filepath.Join(s.books, "link"))
	target, statErr := os.Stat(outside)
	if err != nil || statErr != nil || !os.SameFile(info, target) {
		t.Fatal("测试链接没有指向根目录外", err, statErr)
	}
	s.call(t, "GET", "/api/folders?folder=link", "", 400)
	s.call(t, "PUT", "/api/settings/folder", `{"folder":"link/sub"}`, 400)
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatal("越界创建了目录", err)
	}
}

func TestValidateWebPassword(t *testing.T) {
	for _, tc := range []struct {
		size int
		ok   bool
	}{
		{0, false},
		{7, false},
		{8, true},
		{256, true},
		{257, false},
	} {
		password := strings.Repeat("x", tc.size)
		if err := validateWebPassword(password); (err == nil) != tc.ok {
			t.Errorf("%d 字节：预期有效性为 %t，实际错误为 %v", tc.size, tc.ok, err)
		}
	}
}

func TestLegacyHostSettings(t *testing.T) {
	s := newSite(t)
	// Encrypt the old JSON with the deployed key derivation, independent of the new store.
	key := sha256.Sum256([]byte("zhishi-web settings v1\x00" + accessPassword + "\x00" + testHost))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(map[string]string{"ID": emailSession.ID, "Key": emailSession.Key, "Folder": "original"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.data, "settings.bin")
	blob := box.Seal(nil, nil, plain, nil)
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	s.start(t)
	s.unlock(t)
	checkHostSettings(t, s.call(t, "GET", "/api/settings", "", 200), testHost, "original", true)
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, blob) {
		t.Fatal("读取旧设置不应覆盖原文件")
	}
	traceHostRequests(t, s)
	s.call(t, "PUT", switchHostPath, otherHostBody, 200)
	s.start(t)
	s.unlock(t)
	traceHostRequests(t, s)
	s.call(t, "PUT", switchHostPath, "{\"host\":\""+testHost+"\"}", 200)
	if p := s.app.current(); p.Folder != "original" || p.session() != emailSession {
		t.Fatal("切换后旧账号或目录丢失")
	}
}

type delayedLogin struct {
	*mockSource
	started chan struct{}
	release chan struct{}
}

func (s *delayedLogin) Login(ctx context.Context, email, password string) (catalog.Session, error) {
	close(s.started)
	select {
	case <-s.release:
		return s.mockSource.Login(ctx, email, password)
	case <-ctx.Done():
		return catalog.Session{}, ctx.Err()
	}
}

func TestHostChangeDuringLogin(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	s.source.list = func(catalog.Session, string, string, string, string, int) (catalog.Page, error) {
		return catalog.Page{Books: []catalog.Book{exampleBook}}, nil
	}
	login := &delayedLogin{s.source, make(chan struct{}), make(chan struct{})}
	s.app.sourceFor = func(string) bookSource { return login }
	req := httptest.NewRequestWithContext(t.Context(), "POST", "/api/account", strings.NewReader(accountBody))
	req.Header.Set("X-Book-Host", testHost)
	req.AddCookie(s.access)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); s.handler.ServeHTTP(rec, req) }()
	select {
	case <-login.started:
	case <-done:
		t.Fatal("登录请求未到达书源")
	}
	s.call(t, "PUT", switchHostPath, otherHostBody, 200)
	close(login.release)
	<-done
	if rec.Code != 409 || len(s.app.current().Accounts) != 0 {
		t.Fatal("旧域名的登录写入了新域名")
	}
}
