package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"zhishi/web/internal/catalog"
)

const maxFile = 2 << 30
const maxJobs = 120

type downloadTask struct {
	ID     string       `json:"id"`
	Book   catalog.Book `json:"book"`
	Folder string       `json:"folder"`
	Status string       `json:"status"`
	Bytes  int64        `json:"bytes"`
	Total  int64        `json:"total"`
	File   string       `json:"file,omitempty"`
	Error  string       `json:"error,omitempty"`
}

type queueItem struct {
	task    downloadTask
	account catalog.Session
}

type bookSource interface {
	ImportCookie(context.Context, string) (catalog.Session, error)
	Login(context.Context, string, string) (catalog.Session, error)
	List(context.Context, catalog.Session, string, string, string, string, int) (catalog.Page, error)
	Detail(context.Context, catalog.Session, string, string) (catalog.Book, error)
	File(context.Context, catalog.Session, string, string) (*http.Response, error)
}

type downloads struct {
	mu     sync.Mutex
	items  []*queueItem
	wake   chan struct{}
	root   *os.Root
	source bookSource
}

func newDownloads(root *os.Root, source bookSource) *downloads {
	return &downloads{root: root, source: source, wake: make(chan struct{}, 1)}
}

func (d *downloads) add(book catalog.Book, folder string, session catalog.Session) (downloadTask, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !book.Downloadable {
		return downloadTask{}, errors.New("这本书暂不可下载")
	}
	for _, e := range d.items {
		if e.task.Book.ID == book.ID && e.task.Book.Hash == book.Hash && e.task.Folder == folder && e.account.ID == session.ID && active(e.task.Status) {
			return e.task, nil
		}
	}
	if len(d.items) >= maxJobs {
		index := -1
		for i, e := range d.items {
			if !active(e.task.Status) {
				index = i
				break
			}
		}
		if index == -1 {
			return downloadTask{}, errors.New("下载队列已满，请稍后再试")
		}
		d.items = append(d.items[:index], d.items[index+1:]...)
	}
	book.Description = ""
	book.Cover = ""
	task := downloadTask{ID: rand.Text(), Book: book, Folder: folder, Status: "queued"}
	d.items = append(d.items, &queueItem{task, session})
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return task, nil
}

func active(status string) bool { return status == "queued" || status == "downloading" }

func (d *downloads) snapshot() []downloadTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	items := make([]downloadTask, 0, len(d.items))
	for i := len(d.items) - 1; i >= 0; i-- {
		items = append(items, d.items[i].task)
	}
	return items
}

func (d *downloads) next() *queueItem {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range d.items {
		if e.task.Status == "queued" {
			e.task.Status = "downloading"
			return e
		}
	}
	return nil
}

func (d *downloads) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			for ctx.Err() == nil {
				e := d.next()
				if e == nil {
					break
				}
				jobCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
				name, err := d.save(jobCtx, e)
				cancel()
				d.mu.Lock()
				if err == nil {
					e.task.Status, e.task.File = "done", name
				} else {
					e.task.Status, e.task.Error = "failed", err.Error()
				}
				e.account = catalog.Session{}
				d.mu.Unlock()
			}
		}
	}
}

func reservePart(folder *os.Root, id string) (*os.File, string, error) {
	name := ".zhishi-" + id + ".part"
	f, err := folder.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0664)
	return f, name, err
}

func (d *downloads) save(ctx context.Context, e *queueItem) (string, error) {
	folder, err := prepareFolder(d.root, e.task.Folder, false)
	if err != nil {
		return "", errors.New("下载目录不可用，请检查挂载和权限")
	}
	defer closeResource(folder)
	f, tmp, err := reservePart(folder, e.task.ID)
	if err != nil {
		return "", errors.New("下载目录无法写入，请检查 NAS 权限")
	}
	defer func() {
		if f != nil {
			closeResource(f)
		}
		if err := folder.Remove(tmp); err != nil {
			log.Print("下载临时文件清理失败")
		}
	}()

	res, err := d.source.File(ctx, e.account, e.task.Book.ID, e.task.Book.Hash)
	if err != nil {
		return "", err
	}
	defer closeResource(res.Body)
	if res.ContentLength > maxFile {
		return "", errors.New("文件超过 2 GB 下载上限")
	}
	progress := &progressWriter{dst: f, update: func(bytes int64) {
		d.mu.Lock()
		e.task.Bytes, e.task.Total = bytes, max(0, res.ContentLength)
		d.mu.Unlock()
	}}
	n, err := io.Copy(progress, io.LimitReader(res.Body, maxFile+1))
	if err != nil {
		return "", errors.New("文件传输中断或磁盘写入失败，可重新下载")
	}
	if n > maxFile {
		return "", errors.New("文件超过 2 GB 下载上限")
	}
	if n == 0 || (res.ContentLength >= 0 && n != res.ContentLength) {
		return "", errors.New("文件未完整接收，可重新下载")
	}
	err = errors.Join(f.Sync(), f.Close())
	f = nil
	if err != nil {
		return "", errors.New("文件无法保存，请检查 NAS 空间和权限")
	}
	progress.update(n)
	name, err := publish(folder, tmp, fileName(res, e.task.Book))
	if err != nil {
		return "", errors.New("无法发布文件，请检查目录权限和文件系统是否支持硬链接")
	}
	return name, nil
}

type progressWriter struct {
	dst    io.Writer
	bytes  int64
	last   time.Time
	update func(int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.dst.Write(b)
	p.bytes += int64(n)
	if time.Since(p.last) >= 400*time.Millisecond {
		p.update(p.bytes)
		p.last = time.Now()
	}
	return n, err
}

func publish(dir *os.Root, tmp, file string) (string, error) {
	ext := path.Ext(file)
	stem := strings.TrimSuffix(file, ext)
	for i := 1; i <= 1000; i++ {
		name := file
		if i > 1 {
			name = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		err := dir.Link(tmp, name)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return name, err
	}
	return "", errors.New("文件重名过多")
}

var extensionPattern = regexp.MustCompile("^[a-z0-9]{1,20}$")
var windowsDevice = regexp.MustCompile("(?i)^(con|prn|aux|nul|com[1-9¹²³]|lpt[1-9¹²³])(?:[. ]|$)")

func cleanName(s string) string {
	s = path.Base(strings.ReplaceAll(s, "\\", "/"))
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) || strings.ContainsRune(":*?\"<>|", r) {
			return '_'
		}
		return r
	}, s)
	s = strings.Trim(s, " .")
	if windowsDevice.MatchString(s) {
		s = "_" + s
	}
	return s
}

func fileName(res *http.Response, book catalog.Book) string {
	_, params, _ := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
	name := cleanName(params["filename"])
	if name == "" && res.Request != nil && res.Request.URL != nil {
		segment, _ := url.PathUnescape(path.Base(res.Request.URL.EscapedPath()))
		name = cleanName(segment)
		if name == "file" {
			name = ""
		}
	}
	if name == "" {
		name = cleanName(book.Title)
	}
	if name == "" || name == "/" {
		name = "book-" + book.ID
	}
	ext := path.Ext(name)
	if len(ext) < 2 || !extensionPattern.MatchString(strings.ToLower(ext[1:])) {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	if value := strings.ToLower(book.Extension); extensionPattern.MatchString(value) {
		ext = "." + value
	}
	for len(stem) > 190 {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	return stem + ext
}
