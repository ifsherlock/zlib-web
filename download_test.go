package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"zhishi/web/internal/catalog"
)

// Use a real HTTP response body and the worker's own context for the file transfer.
func (s *testSite) serveFile(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	s.source.file = func(ctx context.Context, session catalog.Session, id, hash string) (*http.Response, error) {
		if session != emailSession || id != exampleBook.ID || hash != exampleBook.Hash {
			return nil, errors.New("下载会话或图书引用错误")
		}
		req, err := http.NewRequestWithContext(ctx, "GET", upstream.URL+"/file", nil)
		if err != nil {
			return nil, err
		}
		return upstream.Client().Do(req)
	}
}

func (s *testSite) runWorker(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.app.queue.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("下载进程未退出")
		}
	})
}

func (s *testSite) waitTask(t *testing.T, id, status string) downloadTask {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		tasks := readJSON[[]downloadTask](t, s.call(t, "GET", "/api/downloads", "", 200))
		for _, task := range tasks {
			if task.ID != id {
				continue
			}
			if task.Status == status && (status != "downloading" || task.Bytes > 0) {
				return task
			}
			if !active(task.Status) {
				t.Fatalf("任务状态 %s，预期 %s，错误 %s", task.Status, status, task.Error)
			}
		}
		select {
		case <-poll.C:
		case <-timeout.C:
			t.Fatalf("等待 %s 超时，任务为 %+v", status, tasks)
		}
	}
}

func checkFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(names)
	if !slices.Equal(got, names) {
		t.Fatalf("目录内容 %q，预期 %q", got, names)
	}
}

func checkContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("文件 %s 内容不匹配，读取 %d 字节，预期 %d，错误 %v", filepath.Base(path), len(got), len(want), err)
	}
}

func TestStreamSurvivesBrowserDisconnect(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	s.call(t, "POST", "/api/account", accountBody, 200)
	s.call(t, "PUT", "/api/settings/folder", `{"folder":"original"}`, 200)
	dir := filepath.Join(s.books, "original")
	old := []byte("original contents")
	for _, name := range []string{"book.epub", "book (2).epub"} {
		if err := os.WriteFile(filepath.Join(dir, name), old, 0600); err != nil {
			t.Fatal(err)
		}
	}
	payload := bytes.Repeat([]byte("PK\x03\x04\x00中文"), 32768)
	split := 32 << 10
	resume := make(chan struct{})
	s.serveFile(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="../../book.pdf"`)
		if _, err := w.Write(payload[:split]); err != nil {
			t.Error(err)
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-resume:
			if _, err := w.Write(payload[split:]); err != nil {
				t.Error(err)
			}
		case <-r.Context().Done():
			t.Error("网页断开导致上游文件请求被取消")
		}
	})
	s.runWorker(t)

	// Close the actual browser connection. The upstream is still waiting for resume.
	web := httptest.NewServer(s.handler)
	t.Cleanup(web.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", web.URL+"/api/downloads", strings.NewReader(downloadBody))
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(s.access)
	req.Header.Set("Content-Type", "application/json")
	req.Close = true
	res, err := web.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var queued downloadTask
	err = json.NewDecoder(res.Body).Decode(&queued)
	if closeErr := res.Body.Close(); err != nil || closeErr != nil || res.StatusCode != 202 || queued.ID == "" {
		t.Fatal("创建下载失败", res.StatusCode, err, closeErr)
	}
	cancel()
	web.CloseClientConnections()
	progress := s.waitTask(t, queued.ID, "downloading")
	if progress.Total != int64(len(payload)) || progress.Bytes > int64(split) || progress.File != "" {
		t.Fatal("未正确报告分段进度", progress)
	}
	checkFiles(t, dir, ".zhishi-"+queued.ID+".part", "book.epub", "book (2).epub")
	duplicate := readJSON[downloadTask](t, s.call(t, "POST", "/api/downloads", downloadBody, 202))
	if duplicate.ID != queued.ID {
		t.Fatal("正在下载时重复创建了任务")
	}

	s.call(t, "PUT", "/api/settings/folder", `{"folder":"new"}`, 200)
	s.call(t, "DELETE", "/api/account", "", 200)
	close(resume)
	done := s.waitTask(t, queued.ID, "done")
	if done.Folder != "original" || done.File != "book (3).epub" || done.Bytes != int64(len(payload)) || done.Total != done.Bytes || done.Error != "" {
		t.Fatal("完成状态错误", done)
	}
	checkContent(t, filepath.Join(dir, done.File), payload)
	checkContent(t, filepath.Join(dir, "book.epub"), old)
	checkContent(t, filepath.Join(dir, "book (2).epub"), old)
	checkFiles(t, dir, "book.epub", "book (2).epub", "book (3).epub")
	checkFiles(t, filepath.Join(s.books, "new"))
	checkFiles(t, s.books, "original", "new")
	q := s.app.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) != 1 || q.items[0].src != (downloadSource{}) {
		t.Fatal("完成后未清除队列凭据")
	}
}

func TestIncompleteTransfers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		length       int64
		body, reason string
	}{
		{"empty", 0, "", "未完整"},
		{"truncated", 128, "PK-short", "中断"},
		{"oversize", maxFile + 1, "", "上限"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSite(t)
			s.unlock(t)
			s.call(t, "POST", "/api/account", accountBody, 200)
			s.serveFile(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.FormatInt(tc.length, 10))
				w.WriteHeader(200)
				if tc.body != "" {
					if _, err := io.WriteString(w, tc.body); err != nil {
						t.Error(err)
					}
				}
			})
			s.runWorker(t)
			task := readJSON[downloadTask](t, s.call(t, "POST", "/api/downloads", downloadBody, 202))
			failed := s.waitTask(t, task.ID, "failed")
			if failed.File != "" || !strings.Contains(failed.Error, tc.reason) {
				t.Fatal("失败原因或文件状态错误", failed)
			}
			checkFiles(t, s.books)
		})
	}
}

func (s *testSite) testDownloadSource() downloadSource {
	return downloadSource{host: testHost, source: s.source, account: emailSession}
}

func TestChunkedTransferWithoutLength(t *testing.T) {
	s := newSite(t)
	s.serveFile(t, func(w http.ResponseWriter, _ *http.Request) {
		for _, chunk := range []string{"PK", "\x00", "end"} {
			if _, err := io.WriteString(w, chunk); err != nil {
				t.Error(err)
				return
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
				return
			}
		}
	})
	item := &queueItem{task: downloadTask{ID: "chunked", Book: exampleBook}, src: s.testDownloadSource()}
	name, err := s.app.queue.save(t.Context(), item)
	if err != nil || name != "测试书.epub" || item.task.Total != 0 || item.task.Bytes != 6 {
		t.Fatal("分块下载失败", name, err)
	}
	checkFiles(t, s.books, name)
	checkContent(t, filepath.Join(s.books, name), []byte("PK\x00end"))
}

func TestShortBodyWithCleanEOF(t *testing.T) {
	// Real HTTP reports unexpected EOF. A reader returning clean EOF still needs a length check.
	s := newSite(t)
	s.source.file = func(context.Context, catalog.Session, string, string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, ContentLength: 10, Body: io.NopCloser(strings.NewReader("123"))}, nil
	}
	item := &queueItem{task: downloadTask{ID: "short", Book: exampleBook}, src: s.testDownloadSource()}
	name, err := s.app.queue.save(t.Context(), item)
	if err == nil || !strings.Contains(err.Error(), "未完整") || name != "" {
		t.Fatal("接受了短文件", err)
	}
	checkFiles(t, s.books)
}

func TestDownloadPathGuards(t *testing.T) {
	s := newSite(t)
	called := false
	s.source.file = func(context.Context, catalog.Session, string, string) (*http.Response, error) {
		called = true
		return nil, errors.New("不应请求文件")
	}
	item := &queueItem{task: downloadTask{ID: "guard", Book: exampleBook}, src: s.testDownloadSource()}
	for _, folder := range []string{"..", "../outside", "/absolute", `..\other`, "missing"} {
		item.task.Folder = folder
		if name, err := s.app.queue.save(t.Context(), item); err == nil || name != "" || called {
			t.Fatalf("未拒绝目录 %q", folder)
		}
	}
	checkFiles(t, s.books)
	existing := filepath.Join(s.books, ".zhishi-guard.part")
	if err := os.WriteFile(existing, []byte("reserved"), 0600); err != nil {
		t.Fatal(err)
	}
	item.task.Folder = ""
	if _, err := s.app.queue.save(t.Context(), item); err == nil || called {
		t.Fatal("覆盖已占用的临时文件")
	}
	checkContent(t, existing, []byte("reserved"))
}

func TestDownloadNames(t *testing.T) {
	for _, tc := range []struct{ name, header, path, title, want string }{
		{"header", `attachment; filename="a.pdf"`, "/b.pdf", "c", "a.epub"},
		{"encoded", `attachment; filename*=UTF-8''..%2F%E4%B9%A6.pdf`, "/file", "c", "书.epub"},
		{"url", "", "/..%2Fbook.pdf?sig=sample", "c", "book.epub"},
		{"device", "", "/file", `C:\temp\CON.txt`, "_CON.epub"},
		{"control", "", "/file", "a\u202eb:?.exe", "a_b__.epub"},
		{"missing", "", "/file", "..", "book-17.epub"},
		{"long", "", "/file", strings.Repeat("图", 100), strings.Repeat("图", 63) + ".epub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := exampleBook
			book.Title = tc.title
			res := &http.Response{Header: make(http.Header), Request: httptest.NewRequest("GET", tc.path, nil)}
			res.Header.Set("Content-Disposition", tc.header)
			if got := fileName(res, book); got != tc.want || !utf8.ValidString(got) || filepath.Base(got) != got {
				t.Fatalf("文件名 %q，预期 %q", got, tc.want)
			}
		})
	}
}

func TestQueueScopeAndOrder(t *testing.T) {
	site := newSite(t)
	q := site.app.queue
	add := func(folder string, account catalog.Session) downloadTask {
		t.Helper()
		src := site.testDownloadSource()
		src.account = account
		task, err := q.add(exampleBook, folder, src)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	a := add("A", emailSession)
	b := add("B", emailSession)
	c := add("A", importedSession)
	if !slices.Equal(q.snapshot(), []downloadTask{c, b, a}) {
		t.Fatal("不同目录或账号的任务被合并，或展示顺序错误")
	}
	for _, want := range []downloadTask{a, b, c} {
		item := q.next()
		if item == nil || item.task.ID != want.ID || item.task.Status != "downloading" {
			t.Fatal("没有按入队顺序处理任务")
		}
	}
	if q.next() != nil {
		t.Fatal("重复取出正在进行的任务")
	}
}

func TestQueueSourceSnapshotAndHostDeduplication(t *testing.T) {
	s := newSite(t)
	s.unlock(t)
	q := s.app.queue
	// Use identical references, folder and credentials. Only the host changes.
	src := s.testDownloadSource()
	s.serveFile(t, func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, "first mirror"); err != nil {
			t.Error(err)
		}
	})
	first, err := q.add(exampleBook, "", src)
	if err != nil {
		t.Fatal(err)
	}
	refs := []bookRef{{ID: exampleBook.ID, Hash: exampleBook.Hash, Title: "占位书名"}}
	src.source = &mockSource{file: func(_ context.Context, account catalog.Session, id, hash string) (*http.Response, error) {
		if account != emailSession || id != exampleBook.ID || hash != exampleBook.Hash {
			return nil, errors.New("第二个书源收到错误的账号或图书引用")
		}
		return &http.Response{StatusCode: 200, ContentLength: -1, Body: io.NopCloser(strings.NewReader("second mirror"))}, nil
	}}
	if result := q.addBatch(refs, "", src); result != (batchResult{Duplicates: 1, Accepted: 1}) {
		t.Fatal("同域名重新创建客户端后未去重", result)
	}
	src.host = "other.test"
	if result := q.addBatch(refs, "", src); result != (batchResult{Added: 1, Accepted: 1}) {
		t.Fatal("跨域名的相同图书被错误合并", result)
	}
	second, err := q.add(exampleBook, "", src)
	if err != nil || second.ID == first.ID || len(q.snapshot()) != 2 {
		t.Fatal("第二个域名的单本请求未复用批次任务", err)
	}
	s.runWorker(t)
	a := s.waitTask(t, first.ID, "done")
	b := s.waitTask(t, second.ID, "done")
	checkContent(t, filepath.Join(s.books, a.File), []byte("first mirror"))
	checkContent(t, filepath.Join(s.books, b.File), []byte("second mirror"))
}
