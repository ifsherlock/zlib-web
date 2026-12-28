package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"zhishi/web/internal/catalog"
)

const (
	batchTestPath = "/api/downloads/batch"
	batchTest17   = `{"id":"17","hash":"aB3","title":"占位书名"}`
	batchTest18   = `{"id":"18","hash":"aB3","title":"不可下载的书"}`
)

func batchTestBody(books ...string) string {
	return `{"books":[` + strings.Join(books, ",") + `]}`
}

func newBatchSite(t *testing.T) *testSite {
	t.Helper()
	s := newSite(t)
	s.unlock(t)
	s.call(t, "POST", "/api/account", accountBody, 200)
	s.call(t, "PUT", "/api/settings/folder", `{"folder":"original"}`, 200)
	return s
}

// Check key presence too: zero counts must be explicit when the queue is full.
func checkBatchReply(t *testing.T, s *testSite, body string, added, duplicates, accepted int) {
	t.Helper()
	w := s.call(t, "POST", batchTestPath, body, 202)
	got := readJSON[map[string]any](t, w)
	want := map[string]any{"added": float64(added), "duplicates": float64(duplicates), "accepted": float64(accepted), "folder": "original"}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v (reply: %v)", key, got[key], value, got)
		}
	}
}

func batchTestBooks(n int) []string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":"%d","hash":"aB3","title":"测试"}`, 1000+i)
	}
	return rows
}

func TestBatchAuthAndValidation(t *testing.T) {
	s := newSite(t)
	valid := batchTestBody(batchTest17)
	s.call(t, "POST", batchTestPath, valid, 401)
	s.unlock(t)
	s.call(t, "POST", batchTestPath, valid, 403)
	if len(s.app.queue.snapshot()) != 0 {
		t.Fatal("未授权请求进入了队列")
	}
	s.call(t, "POST", "/api/account", accountBody, 200)
	for _, tc := range []struct{ name, body string }{
		{"empty", batchTestBody()},
		{"too_many", batchTestBody(batchTestBooks(maxJobs + 1)...)},
		{"invalid_id", batchTestBody(batchTest17, `{"id":"../18","hash":"aB3","title":"测试"}`)},
		{"invalid_hash", batchTestBody(batchTest17, `{"id":"18","hash":"a/b","title":"测试"}`)},
		{"extra_book_field", batchTestBody(batchTest17, `{"id":"18","hash":"aB3","title":"测试","extension":"epub"}`)},
		{"extra_request_field", `{"books":[` + batchTest17 + `],"folder":"other"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.call(t, "POST", batchTestPath, tc.body, 400)
			if len(s.app.queue.snapshot()) != 0 {
				t.Fatal("非法批次中的有效前缀被部分入队")
			}
		})
	}
}

func TestBatchDeduplication(t *testing.T) {
	for _, singleFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("single_first_%t", singleFirst), func(t *testing.T) {
			s := newBatchSite(t)
			single := func() downloadTask {
				return readJSON[downloadTask](t, s.call(t, "POST", "/api/downloads", downloadBody, 202))
			}
			var task downloadTask
			if singleFirst {
				task = single()
				checkBatchReply(t, s, batchTestBody(batchTest17), 0, 1, 1)
			} else {
				sameRef := `{"id":"17","hash":"aB3","title":"不同的书名"}`
				checkBatchReply(t, s, batchTestBody(batchTest17, sameRef), 1, 1, 2)
				task = single()
			}
			checkBatchReply(t, s, batchTestBody(batchTest17), 0, 1, 1)
			jobs := s.app.queue.snapshot()
			if len(jobs) != 1 || jobs[0].ID == "" || jobs[0].ID != task.ID || jobs[0].Status != "queued" {
				t.Fatal("同一图书没有复用原任务")
			}
		})
	}
}

func TestBatchAcceptsExactlyMaxJobs(t *testing.T) {
	s := newBatchSite(t)
	checkBatchReply(t, s, batchTestBody(batchTestBooks(maxJobs)...), maxJobs, 0, maxJobs)
	if got := len(s.app.queue.snapshot()); got != maxJobs {
		t.Fatalf("队列长度 %d，预期 %d", got, maxJobs)
	}
}

func TestBatchCapacityStopsAtFirstUnacceptedBook(t *testing.T) {
	s := newBatchSite(t)
	seed := batchTestBooks(maxJobs - 1)
	checkBatchReply(t, s, batchTestBody(seed...), len(seed), 0, len(seed))
	// One free slot. Count the first duplicate but ignore everything after the rejected book.
	checkBatchReply(t, s, batchTestBody(seed[0], batchTest17, batchTest18, seed[1]), 1, 1, 2)
	full := s.app.queue.snapshot()
	if len(full) != maxJobs || full[0].Book.ID != "17" {
		t.Fatal("最后一个空位没有留给输入顺序中的第一本新书")
	}
	for _, job := range full {
		if job.Book.ID == "18" {
			t.Fatal("已超出可接收前缀的图书仍然入队")
		}
	}
	checkBatchReply(t, s, batchTestBody(batchTest18, seed[0]), 0, 0, 0)
	if !slices.Equal(s.app.queue.snapshot(), full) {
		t.Fatal("满队列收到新批次后发生变化")
	}
}

// Trace both the handler and worker without changing the shared source mock.
type batchTestSource struct {
	*mockSource
	queue *downloads
	mu    sync.Mutex
	calls []string
}

func (m *batchTestSource) record(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call)
}

func (m *batchTestSource) checkCalls(t *testing.T, want ...string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Equal(m.calls, want) {
		t.Fatalf("图书请求顺序 %v，预期 %v", m.calls, want)
	}
}

func (m *batchTestSource) Detail(ctx context.Context, s catalog.Session, id, hash string) (catalog.Book, error) {
	if id == "17" {
		jobs := m.queue.snapshot()
		if len(jobs) != 2 || jobs[1].Book.ID != "18" || jobs[1].Status != "failed" {
			return catalog.Book{}, fmt.Errorf("前一任务尚未结束就开始请求图书 %s 的详情", id)
		}
	}
	m.record("detail " + id)
	return m.mockSource.Detail(ctx, s, id, hash)
}

func (m *batchTestSource) File(ctx context.Context, s catalog.Session, id, hash string) (*http.Response, error) {
	m.record("file " + id)
	return m.mockSource.File(ctx, s, id, hash)
}

func TestBatchWorkerContinuesAfterUnavailableBook(t *testing.T) {
	s := newBatchSite(t)
	source := &batchTestSource{mockSource: s.source, queue: s.app.queue}
	s.app.sourceFor = func(string) bookSource { return source }
	payload := []byte("PK\x03\x04batch-test")
	s.serveFile(t, func(w http.ResponseWriter, _ *http.Request) {
		// No filename in the headers or /file URL: the detail title must be used.
		if _, err := w.Write(payload); err != nil {
			t.Error(err)
		}
	})
	checkBatchReply(t, s, batchTestBody(batchTest18, batchTest17), 2, 0, 2)
	source.checkCalls(t)
	jobs := readJSON[[]downloadTask](t, s.call(t, "GET", "/api/downloads", "", 200))
	if len(jobs) != 2 || jobs[0].Book.ID != "17" || jobs[1].Book.ID != "18" || jobs[0].Status != "queued" || jobs[1].Status != "queued" {
		t.Fatalf("后台进程启动前应该已完整入队，实际为 %+v", jobs)
	}
	if jobs[0].Book.Title != "占位书名" {
		t.Fatal("排队时未保留展示标题")
	}
	// A later change of source must not redirect queued detail or file requests.
	s.app.sourceFor = func(string) bookSource { return &mockSource{} }
	s.call(t, "PUT", "/api/settings/folder", `{"folder":"new"}`, 200)
	s.runWorker(t)
	failed := s.waitTask(t, jobs[1].ID, "failed")
	if failed.Error == "" || failed.File != "" {
		t.Fatal("不可下载的书应有失败原因且不发布文件")
	}
	done := s.waitTask(t, jobs[0].ID, "done")
	source.checkCalls(t, "detail 18", "detail 17", "file 17")
	want := exampleBook.Title + "." + exampleBook.Extension
	if done.Book.Title != exampleBook.Title || done.File != want || done.Folder != "original" || done.Bytes != int64(len(payload)) {
		t.Fatalf("详情或下载目标不正确，实际为 %+v", done)
	}
	original := filepath.Join(s.books, "original")
	checkFiles(t, original, want)
	checkContent(t, filepath.Join(original, want), payload)
	checkFiles(t, filepath.Join(s.books, "new"))
}

type quotaTransport struct{}

func (quotaTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":0,"error":"Daily limit reached"}`))}, nil
}

func TestBatchQuotaStopsOnlyMatchingSession(t *testing.T) {
	s := newBatchSite(t)
	checkBatchReply(t, s, batchTestBody(batchTest17, batchTest18), 2, 0, 2)
	q := s.app.queue
	add := func(folder string, src downloadSource) downloadTask {
		t.Helper()
		task, err := q.add(exampleBook, folder, src)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	// The same session on the same mirror remains blocked across folders and clients.
	add("another-folder", downloadSource{host: testHost, source: &mockSource{}, account: emailSession})
	otherAccount := add("original", downloadSource{host: testHost, source: s.source, account: importedSession})
	otherHost := add("original", downloadSource{host: "other.test", source: s.source, account: emailSession})
	renewed := catalog.Session{ID: emailSession.ID, Key: "new-session"}
	newLogin := add("renewed", downloadSource{host: testHost, source: s.source, account: renewed})
	unaffected := []downloadTask{newLogin, otherHost, otherAccount}
	client := catalog.Client{Host: testHost, HTTP: &http.Client{Transport: quotaTransport{}}}
	_, err := client.Detail(t.Context(), emailSession, "17", "aB3")
	if !catalog.AccountBlocked(err) {
		t.Fatal("未识别下载额度错误", err)
	}
	q.finish(q.next(), "", err)
	tasks := q.snapshot()
	if len(tasks) != len(unaffected)+3 || !slices.Equal(tasks[:len(unaffected)], unaffected) {
		t.Fatal("额度错误影响了其他域名、账号或新会话")
	}
	for _, task := range tasks[len(unaffected):] {
		if task.Status != "failed" || task.Error != err.Error() {
			t.Fatal("应停止额度不足的账号队列并显示原因")
		}
	}
	for _, item := range q.items {
		if item.task.Status == "failed" && item.src != (downloadSource{}) {
			t.Fatal("失败任务仍持有书源或会话")
		}
	}
}
