package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"zhishi/web/internal/catalog"
)

const bookFilePath = "/api/books/17/aB3/file"

func newStreamSite(t *testing.T) *testSite {
	t.Helper()
	s := newSite(t)
	s.unlock(t)
	s.call(t, "POST", "/api/account", accountBody, 200)
	t.Cleanup(func() {
		if len(s.app.queue.snapshot()) != 0 {
			t.Error("手机文件请求进入了 NAS 队列")
		}
		checkFiles(t, s.books)
	})
	return s
}

func TestBookFileAccess(t *testing.T) {
	s := newSite(t)
	s.call(t, "POST", bookFilePath, "", 401)
	s.unlock(t)
	s.call(t, "POST", bookFilePath, "", 403)
	s.call(t, "POST", "/api/account", accountBody, 200)
	s.app.sourceFor = func(string) bookSource {
		t.Fatal("无效请求访问了书源")
		return nil
	}
	for _, method := range []string{"GET", "HEAD"} {
		if w := s.call(t, method, bookFilePath, "", 405); w.Header().Get("Allow") != "POST" {
			t.Errorf("%s 未限定为 POST", method)
		}
	}
	for _, hosts := range [][]string{nil, {""}, {otherBookHost}, {testHost, otherBookHost}} {
		r := httptest.NewRequestWithContext(t.Context(), "POST", bookFilePath, nil)
		r.AddCookie(s.access)
		for _, host := range hosts {
			r.Header.Add("X-Book-Host", host)
		}
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		if w.Code != 409 {
			t.Errorf("域名头 %q 得到 %d，期望 409", hosts, w.Code)
		}
	}
	s.call(t, "POST", "/api/books/bad!/aB3/file", "", 400)
	s.call(t, "POST", "/api/books/17/a%2Fb/file", "", 400)
	s.call(t, "POST", bookFilePath+"?folder=test", "", 400)
	s.call(t, "POST", bookFilePath, `{"id":"18"}`, 400)
}

func TestBookFileRequiresDownloadableDetail(t *testing.T) {
	s := newStreamSite(t)
	calls := 0
	s.source.file = func(context.Context, catalog.Session, string, string) (*http.Response, error) {
		calls++
		return nil, errors.New("今日下载额度已用完")
	}
	s.call(t, "GET", "/api/books/17/aB3", "", 200)
	s.call(t, "POST", "/api/books/17/bad/file", "", 422)
	s.call(t, "POST", "/api/books/18/aB3/file", "", 422)
	if calls != 0 {
		t.Fatal("仅查看详情或不可下载时请求了文件")
	}
	w := s.call(t, "POST", bookFilePath, "", 422)
	if calls != 1 || !strings.Contains(w.Body.String(), "额度") {
		t.Fatal("上游失败被重试或丢失错误提示")
	}
}

type changingStreamSource struct {
	*mockSource
	change func()
}

func (s changingStreamSource) Detail(ctx context.Context, session catalog.Session, id, hash string) (catalog.Book, error) {
	book, err := s.mockSource.Detail(ctx, session, id, hash)
	s.change()
	return book, err
}

func TestBookFileSessionChange(t *testing.T) {
	for _, change := range []string{"host", "account"} {
		t.Run(change, func(t *testing.T) {
			s := newStreamSite(t)
			s.source.file = func(context.Context, catalog.Session, string, string) (*http.Response, error) {
				t.Fatal("详情确认时登录或域名已变化，仍然请求了文件")
				return nil, nil
			}
			s.app.sourceFor = func(string) bookSource {
				return changingStreamSource{s.source, func() {
					s.app.mu.Lock()
					defer s.app.mu.Unlock()
					if change == "host" {
						s.app.prefs.Host = otherBookHost
						s.app.prefs.setSession(emailSession)
					} else {
						s.app.prefs.setSession(importedSession)
					}
				}}
			}
			s.call(t, "POST", bookFilePath, "", 409)
		})
	}
}

func TestBookFileStream(t *testing.T) {
	payload := bytes.Repeat([]byte("PK\x03\x04\x00中文"), 32768)
	for _, size := range []int64{int64(len(payload)), -1} {
		t.Run(strconv.FormatInt(size, 10), func(t *testing.T) {
			s := newStreamSite(t)
			calls := 0
			s.source.file = func(ctx context.Context, session catalog.Session, id, hash string) (*http.Response, error) {
				calls++
				if session != emailSession || id != exampleBook.ID || hash != exampleBook.Hash {
					t.Fatal("请求的账号或图书引用错误")
				}
				header := make(http.Header)
				header.Set("Content-Type", "application/epub+zip")
				header.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": "../../中文 书.pdf"}))
				header.Set("Set-Cookie", "private=value")
				header.Set("Location", "https://files.test/path?sig=example")
				header.Set("X-Private", "secret")
				return &http.Response{StatusCode: 200, Header: header, ContentLength: size, Body: io.NopCloser(bytes.NewReader(payload))}, nil
			}
			w := s.call(t, "POST", bookFilePath, "", 200)
			if calls != 1 || !bytes.Equal(w.Body.Bytes(), payload) {
				t.Fatalf("请求文件 %d 次，收到 %d 字节，预期 %d", calls, w.Body.Len(), len(payload))
			}
			h := w.Result().Header
			if h.Get("Content-Type") != "application/octet-stream" || h.Get("Set-Cookie") != "" || h.Get("Location") != "" || h.Get("X-Private") != "" {
				t.Fatal("文件类型错误或透传了上游响应头")
			}
			disposition := h.Get("Content-Disposition")
			kind, params, err := mime.ParseMediaType(disposition)
			if err != nil || kind != "attachment" || params["filename"] != "中文 书.epub" || !strings.Contains(disposition, "filename*=utf-8''") {
				t.Fatalf("文件名或附件编码不正确 %q", disposition)
			}
			want := ""
			if size >= 0 {
				want = strconv.FormatInt(size, 10)
			}
			if h.Get("Content-Length") != want {
				t.Errorf("Content-Length = %q，期望 %q", h.Get("Content-Length"), want)
			}
		})
	}
}

func TestBookFileRejectedBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int64
		body   io.Reader
		status int
	}{
		{"oversize", maxFile + 1, iotest.ErrReader(errors.New("不应读取")), 413},
		{"empty", 0, strings.NewReader(""), 502},
		{"empty_chunked", -1, strings.NewReader(""), 502},
		{"read_failure", 128, iotest.ErrReader(io.ErrUnexpectedEOF), 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStreamSite(t)
			s.source.file = func(context.Context, catalog.Session, string, string) (*http.Response, error) {
				return &http.Response{StatusCode: 200, ContentLength: tc.length, Body: io.NopCloser(tc.body)}, nil
			}
			w := s.call(t, "POST", bookFilePath, "", tc.status)
			if w.Header().Get("Content-Disposition") != "" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
				t.Fatal("传输前的错误被当作文件返回")
			}
		})
	}
}

func requestBookFile(t *testing.T, s *testSite) *http.Response {
	t.Helper()
	server := httptest.NewServer(s.handler)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+bookFilePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(s.access)
	req.Header.Set("X-Book-Host", testHost)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestBookFileDisconnectCancelsUpstream(t *testing.T) {
	s := newStreamSite(t)
	stopped := make(chan struct{})
	s.serveFile(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.WriteString(w, "PK"); err != nil {
			t.Error(err)
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-time.After(5 * time.Second):
			t.Error("手机断开后仍在向上游下载")
		}
	})
	res := requestBookFile(t, s)
	closeResource(res.Body)
	select {
	case <-stopped:
	case <-res.Request.Context().Done():
		t.Fatal("上游未收到取消信号")
	}
}

// Use a real client to distinguish an aborted chunked response from a clean EOF.
func TestBookFileTransferEnd(t *testing.T) {
	const prefix = "PK\x03\x04"
	for _, tc := range []struct {
		name   string
		length int64
		end    error
		fail   bool
	}{
		{"chunked", -1, nil, false},
		{"truncated", 100, nil, true},
		{"interrupted_chunked", -1, io.ErrUnexpectedEOF, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStreamSite(t)
			reader, writer := io.Pipe()
			s.source.file = func(context.Context, catalog.Session, string, string) (*http.Response, error) {
				body := io.MultiReader(strings.NewReader(prefix), reader)
				return &http.Response{StatusCode: 200, ContentLength: tc.length, Body: io.NopCloser(body)}, nil
			}
			defer closeResource(writer)
			res := requestBookFile(t, s)
			defer closeResource(res.Body)
			var first [len(prefix)]byte
			if _, err := io.ReadFull(res.Body, first[:]); err != nil || string(first[:]) != prefix || res.ContentLength != tc.length {
				t.Fatal("未在上游结束前收到首段数据或长度错误", err)
			}
			checkFiles(t, s.books)
			if err := writer.CloseWithError(tc.end); err != nil {
				t.Fatal(err)
			}
			tail, err := io.ReadAll(res.Body)
			if len(tail) != 0 || (err != nil) != tc.fail || res.Request.Context().Err() != nil {
				t.Fatalf("流尾多出 %d 字节，读取错误 %v，期望失败 %t", len(tail), err, tc.fail)
			}
		})
	}
}

type streamRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *streamRecorder) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestBookFileWriteDeadline(t *testing.T) {
	s := newStreamSite(t)
	w := &streamRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.source.file = func(ctx context.Context, _ catalog.Session, _, _ string) (*http.Response, error) {
		deadline, ok := ctx.Deadline()
		if !ok || !deadline.Equal(w.deadline) || time.Until(deadline) < time.Minute || time.Until(deadline) > downloadTimeout {
			t.Fatal("文件请求没有在取文件前延长并限制写超时")
		}
		return &http.Response{StatusCode: 200, ContentLength: 2, Body: io.NopCloser(strings.NewReader("PK"))}, nil
	}
	r := httptest.NewRequestWithContext(t.Context(), "POST", bookFilePath, nil)
	r.AddCookie(s.access)
	r.Header.Set("X-Book-Host", testHost)
	s.handler.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != "PK" {
		t.Fatal("文件传输失败")
	}
}

// io.Discard only counts the bytes, so the 2 GiB boundary needs no large fixture.
type sizeOnlyReader struct{}

func (sizeOnlyReader) Read(p []byte) (int, error) { return len(p), nil }

func TestBookFileUnknownSizeLimit(t *testing.T) {
	for _, size := range []int64{maxFile, maxFile + 1} {
		body := io.NopCloser(io.LimitReader(sizeOnlyReader{}, size))
		n, err := copyDownload(io.Discard, &http.Response{ContentLength: -1, Body: body})
		if n != maxFile || size == maxFile && err != nil || size > maxFile && !errors.Is(err, errFileTooLarge) {
			t.Fatalf("源大小 %d，实际输出 %d，错误 %v", size, n, err)
		}
	}
}
