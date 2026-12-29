package main

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"time"
)

func (a *app) streamBook(w http.ResponseWriter, r *http.Request, p preferences) {
	if r.URL.RawQuery != "" || r.ContentLength != 0 {
		problem(w, 400, errors.New("下载请求不接受额外参数"))
		return
	}
	src, book, ok := a.downloadDetail(w, r, p, r.PathValue("id"), r.PathValue("hash"))
	if !ok {
		return
	}
	if !book.Downloadable {
		problem(w, 422, errUnavailable)
		return
	}
	// The user may have switched accounts or mirrors while detail was loading.
	current := a.current()
	if current.Host != src.host || current.session() != src.account {
		problem(w, 409, errors.New("服务域名或登录账号已改变，请刷新页面"))
		return
	}

	// Replace the server's short API write timeout only for this response.
	deadline := time.Now().Add(downloadTimeout)
	ctrl := http.NewResponseController(w)
	if err := ctrl.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		problem(w, 500, errors.New("无法设置文件传输超时"))
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	res, err := src.source.File(ctx, src.account, book.ID, book.Hash)
	if err != nil {
		problem(w, 422, err)
		return
	}
	defer closeResource(res.Body)
	out := &attachmentWriter{w: w, name: fileName(res, book), size: res.ContentLength}
	if _, err := copyDownload(out, res); err != nil {
		if out.started {
			// Never append JSON or let a truncated chunked response end with clean EOF.
			panic(http.ErrAbortHandler)
		}
		if errors.Is(err, errFileTooLarge) {
			problem(w, http.StatusRequestEntityTooLarge, err)
			return
		}
		problem(w, http.StatusBadGateway, err)
	}
}

// Delay all attachment headers until the first bytes have actually arrived.
type attachmentWriter struct {
	w       http.ResponseWriter
	name    string
	size    int64
	started bool
}

func (a *attachmentWriter) Write(b []byte) (int, error) {
	if a.started {
		return a.w.Write(b)
	}
	a.started = true
	h := a.w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.name}))
	if a.size > 0 {
		h.Set("Content-Length", strconv.FormatInt(a.size, 10))
	}
	n, err := a.w.Write(b)
	if err == nil {
		err = http.NewResponseController(a.w).Flush()
	}
	return n, err
}
