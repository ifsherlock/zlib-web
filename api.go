package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"zhishi/web/internal/catalog"
)

const cookieName = "zhishi_access"

type app struct {
	source      bookSource
	queue       *downloads
	store       diskSettings
	mu          sync.Mutex
	prefs       preferences
	host, token string
	pass        [32]byte
}

func newApp(source bookSource, q *downloads, store diskSettings, prefs preferences, password, host string) *app {
	return &app{source: source, queue: q, store: store, prefs: prefs, host: host, token: rand.Text(), pass: sha256.Sum256([]byte(password))}
}

func (a *app) routes(static fs.FS) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /api/access", a.loginAccess)
	mux.HandleFunc("POST /api/access/logout", a.logoutAccess)
	mux.HandleFunc("GET /api/settings", a.authorize(a.settings))
	mux.HandleFunc("PUT /api/settings/folder", a.authorize(a.changeFolder))
	mux.HandleFunc("GET /api/folders", a.authorize(a.folders))
	mux.HandleFunc("POST /api/account", a.authorize(a.loginAccount))
	mux.HandleFunc("DELETE /api/account", a.authorize(a.logoutAccount))
	mux.HandleFunc("GET /api/books", a.authorize(a.listBooks))
	mux.HandleFunc("GET /api/books/{id}/{hash}", a.authorize(a.detail))
	mux.HandleFunc("GET /api/downloads", a.authorize(a.listDownloads))
	mux.HandleFunc("POST /api/downloads", a.authorize(a.startDownload))
	mux.HandleFunc("POST /api/downloads/batch", a.authorize(a.startBatch))
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https:; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		protected.ServeHTTP(w, r)
	})
}

func (a *app) authorize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(cookieName)
		if err != nil || !hmac.Equal([]byte(cookie.Value), []byte(a.token)) {
			problem(w, 401, errors.New("请解锁芝士读书"))
			return
		}
		next(w, r)
	}
}

func setAccess(w http.ResponseWriter, r *http.Request, token string, age int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", MaxAge: age, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

func (a *app) loginAccess(w http.ResponseWriter, r *http.Request) {
	var input struct{ Password string }
	if !decode(w, r, &input) {
		return
	}
	hash := sha256.Sum256([]byte(input.Password))
	if !hmac.Equal(a.pass[:], hash[:]) {
		select {
		case <-time.After(450 * time.Millisecond):
		case <-r.Context().Done():
		}
		problem(w, 401, errors.New("访问密码错误"))
		return
	}
	setAccess(w, r, a.token, 7*24*3600)
	w.WriteHeader(204)
}

func (a *app) logoutAccess(w http.ResponseWriter, r *http.Request) {
	setAccess(w, r, "", -1)
	w.WriteHeader(204)
}

func (a *app) current() preferences {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prefs
}

func (a *app) update(edit func(*preferences)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	updated := a.prefs
	edit(&updated)
	if err := a.store.save(updated); err != nil {
		return errors.New("无法保存设置，请检查配置目录权限和剩余空间")
	}
	a.prefs = updated
	return nil
}

func (a *app) settings(w http.ResponseWriter, _ *http.Request) {
	prefs := a.current()
	reply(w, 200, map[string]any{"folder": prefs.Folder, "loggedIn": prefs.ID != "", "host": a.host, "batchLimit": maxJobs})
}

func (a *app) changeFolder(w http.ResponseWriter, r *http.Request) {
	var input struct{ Folder string }
	if !decode(w, r, &input) {
		return
	}
	input.Folder = strings.TrimSpace(input.Folder)
	if err := validateFolder(input.Folder); err != nil {
		problem(w, 400, err)
		return
	}
	folder, err := prepareFolder(a.queue.root, input.Folder, true)
	if err != nil {
		problem(w, 400, errors.New("无法打开下载目录，请检查 NAS 权限"))
		return
	}
	defer closeResource(folder)
	if err = writable(folder); err != nil {
		problem(w, 400, errors.New("下载目录无法写入，请检查 NAS 权限"))
		return
	}
	if err = a.update(func(p *preferences) { p.Folder = input.Folder }); err != nil {
		problem(w, 500, err)
		return
	}
	a.settings(w, r)
}

func (a *app) folders(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("folder")
	dir, err := prepareFolder(a.queue.root, p, false)
	if err != nil {
		problem(w, 400, errors.New("无法打开该文件夹"))
		return
	}
	defer closeResource(dir)
	handle, err := dir.Open(".")
	if err != nil {
		problem(w, 400, errors.New("无法读取该文件夹"))
		return
	}
	defer closeResource(handle)
	children := []string{}
	for len(children) < 300 {
		entries, err := handle.ReadDir(100)
		if err != nil && !errors.Is(err, io.EOF) {
			problem(w, 400, errors.New("无法读取该文件夹"))
			return
		}
		for _, f := range entries {
			if f.IsDir() && validateFolder(f.Name()) == nil {
				children = append(children, f.Name())
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if r.Context().Err() != nil {
			return
		}
	}
	sort.Strings(children)
	reply(w, 200, children)
}

func (a *app) loginAccount(w http.ResponseWriter, r *http.Request) {
	var input struct{ Email, Password, Cookie string }
	if !decode(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var account catalog.Session
	var err error
	if input.Cookie != "" {
		account, err = a.source.ImportCookie(ctx, input.Cookie)
	} else {
		account, err = a.source.Login(ctx, input.Email, input.Password)
	}
	if err != nil {
		problem(w, 422, err)
		return
	}
	if err := a.update(func(p *preferences) { p.ID, p.Key = account.ID, account.Key }); err != nil {
		problem(w, 500, err)
		return
	}
	a.settings(w, r)
}

func (a *app) logoutAccount(w http.ResponseWriter, r *http.Request) {
	if err := a.update(func(p *preferences) { p.ID, p.Key = "", "" }); err != nil {
		problem(w, 500, err)
		return
	}
	a.settings(w, r)
}

func (a *app) listBooks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := q.Get("kind")
	if kind == "" {
		kind = "popular"
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page > 10000 || len(q.Get("q")) > 500 || len(q.Get("language")) > 50 || len(q.Get("extension")) > 20 {
		problem(w, 400, errors.New("搜索条件过长"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	result, err := a.source.List(ctx, a.current().session(), kind, q.Get("q"), q.Get("language"), q.Get("extension"), page)
	if err != nil {
		problem(w, 422, err)
		return
	}
	reply(w, 200, result)
}

func (a *app) detail(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	book, err := a.source.Detail(ctx, a.current().session(), r.PathValue("id"), r.PathValue("hash"))
	if err != nil {
		problem(w, 422, err)
		return
	}
	reply(w, 200, book)
}

func (a *app) listDownloads(w http.ResponseWriter, _ *http.Request) {
	reply(w, 200, a.queue.snapshot())
}

func (a *app) downloadSettings(w http.ResponseWriter) (preferences, bool) {
	p := a.current()
	if p.ID == "" {
		problem(w, 403, errors.New("请先在设置中登录 Z-Library"))
		return preferences{}, false
	}
	return p, true
}

func (a *app) startDownload(w http.ResponseWriter, r *http.Request) {
	var input struct{ ID, Hash string }
	if !decode(w, r, &input) {
		return
	}
	if !catalog.ValidRef(input.ID, input.Hash) {
		problem(w, 400, errors.New("图书编号无效"))
		return
	}
	p, ok := a.downloadSettings(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	book, err := a.source.Detail(ctx, p.session(), input.ID, input.Hash)
	if err != nil {
		problem(w, 422, err)
		return
	}
	task, err := a.queue.add(book, p.Folder, p.session())
	if err != nil {
		problem(w, 422, err)
		return
	}
	reply(w, 202, task)
}

func (a *app) startBatch(w http.ResponseWriter, r *http.Request) {
	p, ok := a.downloadSettings(w)
	if !ok {
		return
	}
	var input struct{ Books []bookRef }
	if !decodeLimit(w, r, &input, 256<<10) {
		return
	}
	if len(input.Books) == 0 || len(input.Books) > maxJobs {
		problem(w, 400, errors.New("批量下载数量超出范围"))
		return
	}
	for _, b := range input.Books {
		if !catalog.ValidRef(b.ID, b.Hash) || len(b.Title) > 1024 {
			problem(w, 400, errors.New("图书信息无效"))
			return
		}
	}
	reply(w, 202, a.queue.addBatch(input.Books, p.Folder, p.session()))
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	return decodeLimit(w, r, target, 16<<10)
}

func decodeLimit(w http.ResponseWriter, r *http.Request, target any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(target) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		problem(w, 400, errors.New("提交参数无效"))
		return false
	}
	return true
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, err error) {
	reply(w, status, map[string]string{"error": err.Error()})
}
