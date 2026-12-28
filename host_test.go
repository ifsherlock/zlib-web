package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zhishi/web/internal/catalog"
)

const (
	switchHostPath = "/api/settings/host"
	otherBookHost  = "librella.tw"
	otherHostBody  = `{"host":"` + otherBookHost + `"}`
	hostTestFolder = "中文/新书"
)

type hostTestSettings struct {
	Host     string   `json:"host"`
	Hosts    []string `json:"hosts"`
	Folder   string   `json:"folder"`
	LoggedIn *bool    `json:"loggedIn"`
}

func checkHostSettings(t *testing.T, w *httptest.ResponseRecorder, host, folder string, loggedIn bool) hostTestSettings {
	t.Helper()
	got := readJSON[hostTestSettings](t, w)
	if got.Host != host || got.Folder != folder {
		t.Fatalf("域名和目录为 %q、%q，期望 %q、%q", got.Host, got.Folder, host, folder)
	}
	if got.LoggedIn == nil || *got.LoggedIn != loggedIn {
		t.Fatalf("%s 缺少或返回了错误的登录状态，期望 %t", host, loggedIn)
	}
	return got
}

// 搜索经过真实路由，记录它实际交给模拟书源的域名和会话。
type hostTrace struct {
	probes        []string
	imports       []string
	probePage     catalog.Page
	probeErr      error
	searchHost    string
	searchSession catalog.Session
}

type hostTestSource struct {
	*mockSource
	host  string
	trace *hostTrace
}

func (m *hostTestSource) ImportCookie(ctx context.Context, value string) (catalog.Session, error) {
	m.trace.imports = append(m.trace.imports, m.host)
	return m.mockSource.ImportCookie(ctx, value)
}

func traceHostRequests(t *testing.T, s *testSite) *hostTrace {
	t.Helper()
	trace := &hostTrace{probePage: catalog.Page{Books: []catalog.Book{exampleBook}}}
	s.app.sourceFor = func(host string) bookSource {
		list := func(session catalog.Session, kind, _, _, _ string, _ int) (catalog.Page, error) {
			switch kind {
			case "popular":
				trace.probes = append(trace.probes, host)
				if session != (catalog.Session{}) {
					t.Error("域名探测携带了账号凭据")
				}
				return trace.probePage, trace.probeErr
			case "search":
				trace.searchHost, trace.searchSession = host, session
				return catalog.Page{Books: []catalog.Book{exampleBook}}, nil
			default:
				return catalog.Page{}, errors.New("未预期的图书列表请求")
			}
		}
		return &hostTestSource{mockSource: &mockSource{list: list}, host: host, trace: trace}
	}
	return trace
}

func (h *hostTrace) checkProbe(t *testing.T) {
	t.Helper()
	if len(h.probes) == 0 {
		t.Fatal("切换前没有探测目标域名")
	}
	for _, host := range h.probes {
		if host != otherBookHost {
			t.Fatalf("探测了 %q，期望 %q", host, otherBookHost)
		}
	}
}

func (h *hostTrace) checkCurrent(t *testing.T, s *testSite, host string, session catalog.Session) {
	t.Helper()
	w := s.call(t, "GET", "/api/settings", "", 200)
	checkHostSettings(t, w, host, hostTestFolder, session != (catalog.Session{}))
	h.searchHost = ""
	s.call(t, "GET", "/api/books?kind=search&q=book", "", 200)
	if h.searchHost != host || h.searchSession != session {
		t.Fatalf("期望用 %s 的独立会话搜索，实际请求域名 %q 或账号不匹配", host, h.searchHost)
	}
}

func checkHostAfterRestart(t *testing.T, s *testSite, host string, session catalog.Session) {
	t.Helper()
	s.start(t)
	trace := traceHostRequests(t, s)
	s.unlock(t)
	trace.checkCurrent(t, s, host, session)
}

func loggedInHostSite(t *testing.T) (*testSite, *hostTrace) {
	t.Helper()
	s := newSite(t)
	trace := traceHostRequests(t, s)
	s.unlock(t)
	s.call(t, "POST", "/api/account", accountBody, 200)
	s.call(t, "PUT", "/api/settings/folder", `{"folder":"`+hostTestFolder+`"}`, 200)
	return s, trace
}

func TestHostOptionsAndAccess(t *testing.T) {
	s := newSite(t)
	trace := traceHostRequests(t, s)
	s.call(t, "PUT", switchHostPath, otherHostBody, 401)
	s.unlock(t)
	w := s.call(t, "GET", "/api/settings", "", 200)
	hosts := checkHostSettings(t, w, testHost, "", false).Hosts
	for _, host := range []string{testHost, "zlib.bz", otherBookHost} {
		if !slices.Contains(hosts, host) {
			t.Errorf("可选域名缺少 %q", host)
		}
	}
	s.call(t, "PUT", switchHostPath, `{"host":"librella.tw.invalid"}`, 400)
	if len(trace.probes) != 0 {
		t.Fatal("未授权或不在列表的域名触发了上游探测")
	}
	checkHostSettings(t, s.call(t, "GET", "/api/settings", "", 200), testHost, "", false)
}

func TestHostSwitchSessionsAndRestart(t *testing.T) {
	s, trace := loggedInHostSite(t)
	w := s.call(t, "PUT", switchHostPath, otherHostBody, 200)
	checkHostSettings(t, w, otherBookHost, hostTestFolder, false)
	trace.checkProbe(t)
	trace.checkCurrent(t, s, otherBookHost, catalog.Session{})
	s.call(t, "POST", "/api/account", importBody, 200)
	if !slices.Equal(trace.imports, []string{otherBookHost}) {
		t.Fatalf("导入登录凭据的目标域名错误，实际为 %q", trace.imports)
	}
	trace.checkCurrent(t, s, otherBookHost, importedSession)

	w = s.call(t, "PUT", switchHostPath, `{"host":"`+testHost+`"}`, 200)
	checkHostSettings(t, w, testHost, hostTestFolder, true)
	trace.checkCurrent(t, s, testHost, emailSession)
	s.call(t, "PUT", switchHostPath, otherHostBody, 200)
	trace.checkCurrent(t, s, otherBookHost, importedSession)

	checkHostAfterRestart(t, s, otherBookHost, importedSession)
}

func TestHostSwitchRejectsStaleLogin(t *testing.T) {
	s, trace := loggedInHostSite(t)
	s.call(t, "PUT", switchHostPath, otherHostBody, 200)
	req := httptest.NewRequestWithContext(t.Context(), "POST", "/api/account", strings.NewReader(importBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Book-Host", testHost)
	req.AddCookie(s.access)
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	if len(trace.imports) != 0 {
		t.Fatalf("旧标签页凭据被发送到 %q", trace.imports)
	}
	if w.Code != 409 {
		t.Fatalf("旧标签页登录返回 %d，期望 409", w.Code)
	}
	trace.checkCurrent(t, s, otherBookHost, catalog.Session{})
}

func TestHostSwitchProbeFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"请求失败", errors.New("镜像不可用")},
		{"空书单", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, trace := loggedInHostSite(t)
			// 错误与空结果分别校验，防止只判断书单长度而忽略上游错误。
			trace.probeErr = tc.err
			if tc.err == nil {
				trace.probePage = catalog.Page{Books: []catalog.Book{}}
			}
			s.call(t, "PUT", switchHostPath, otherHostBody, 422)
			trace.checkProbe(t)
			trace.checkCurrent(t, s, testHost, emailSession)
			checkHostAfterRestart(t, s, testHost, emailSession)
		})
	}
}

func TestHostSwitchSaveFailure(t *testing.T) {
	s, trace := loggedInHostSite(t)
	// 把保存目录指向已存在的普通文件，确保即使有管理员权限也无法写入。
	s.app.store.folder = filepath.Join(s.data, "settings.bin")
	s.call(t, "PUT", switchHostPath, otherHostBody, 500)
	trace.checkCurrent(t, s, testHost, emailSession)
	checkHostAfterRestart(t, s, testHost, emailSession)
}
