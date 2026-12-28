package catalog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	maxProtocol  = 64 << 10
	maxRedirects = 5
)

var (
	errLink = errors.New("下载链接缺失或不安全")
	errFile = errors.New("服务器没有返回有效的图书文件")
)

// File returns a streaming 200 response. The caller must close its Body.
func (c Client) File(ctx context.Context, s Session, id, hash string) (*http.Response, error) {
	if !ValidRef(id, hash) {
		return nil, errRef
	}
	if !s.valid() {
		return nil, errLogin
	}
	target := c.endpoint("/book/" + id + "/" + hash + "/file")
	for hop := 0; hop <= maxRedirects; hop++ {
		resp, err := c.request(ctx, s, target, nil)
		if err != nil {
			return nil, err
		}
		// The first hop alone is authenticated, even if the chain returns to the mirror.
		s = Session{}
		link, err := inspect(ctx, resp)
		if err == nil && link == "" {
			resp.Header.Del("Set-Cookie")
			if resp.Request != nil {
				u := *resp.Request.URL
				u.RawQuery, u.Fragment = "", ""
				resp.Request = &http.Request{Method: http.MethodGet, URL: &u}
			}
			return resp, nil
		}
		if closeErr := resp.Body.Close(); err == nil && closeErr != nil {
			return nil, errNetwork
		}
		if err != nil {
			return nil, err
		}
		base, err := url.Parse(target)
		if err != nil {
			return nil, errLink
		}
		next, err := base.Parse(link)
		if err != nil || !standardHTTPS(next) || next.String() == target {
			return nil, errLink
		}
		target = next.String()
	}
	return nil, errors.New("下载跳转次数过多")
}

// Peek only through leading whitespace, leaving the buffered reader on the stream.
func prefix(r *bufio.Reader) ([]byte, error) {
	offset := 0
	for offset < maxProtocol {
		if _, err := r.Peek(offset + 1); err != nil {
			return nil, err
		}
		data, err := r.Peek(r.Buffered())
		if err != nil {
			return nil, err
		}
		if offset == 0 && data[0] == 0xef {
			if data, err = r.Peek(3); err != nil {
				return nil, err
			}
			if bytes.HasPrefix(data, []byte("\xef\xbb\xbf")) {
				offset = 3
			}
		}
		p := bytes.TrimLeft(data[offset:], " \r\n\t")
		if len(p) > 0 {
			// A real RTF file starts with a brace followed by a backslash.
			if p[0] == '{' && len(p) < 5 && len(data)-len(p)+5 <= maxProtocol {
				start := len(data) - len(p)
				data, err = r.Peek(start + 5)
				if err != nil && !errors.Is(err, io.EOF) {
					return nil, err
				}
				p = data[start:]
			}
			return p, nil
		}
		offset = len(data)
	}
	return nil, errLarge
}

type stream struct {
	io.Reader
	io.Closer
}

func inspect(ctx context.Context, resp *http.Response) (string, error) {
	switch resp.StatusCode {
	case 301, 302, 303, 307, 308:
		location := strings.TrimSpace(resp.Header.Get("Location"))
		if location == "" {
			return "", errLink
		}
		return location, nil
	}
	r := bufio.NewReaderSize(resp.Body, maxProtocol)
	p, err := prefix(r)
	if err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, errLarge) {
			return "", err
		}
		return "", networkError(ctx)
	}
	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if resp.StatusCode != 200 || strings.Contains(mime, "json") || (len(p) > 0 && (p[0] == '{' || p[0] == '[') && !bytes.HasPrefix(p, []byte("{\\rtf"))) {
		data, err := bounded(ctx, r, maxProtocol)
		if err != nil {
			return "", err
		}
		root := decode(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
		if err := responseError(root, resp.StatusCode, "/file"); err != nil {
			return "", err
		}
		if resp.StatusCode != 200 {
			return "", errFile
		}
		return fileLink(root)
	}
	if len(p) == 0 || p[0] == '<' || !fileType(mime, resp.Header.Get("Content-Disposition")) {
		return "", errFile
	}
	resp.Body = stream{r, resp.Body}
	return "", nil
}

func fileType(mime, disposition string) bool {
	switch mime {
	case "text/plain", "text/rtf":
		return disposition != ""
	case "application/javascript", "application/x-www-form-urlencoded", "application/x-sh", "application/problem+xml":
		return false
	default:
		return mime == "" || strings.HasPrefix(mime, "application/") && !strings.Contains(mime, "html") && !strings.Contains(mime, "xml")
	}
}

func fileLink(root object) (string, error) {
	file, _ := root["file"].(object)
	if v, ok := file["allowDownload"]; ok && v != true && field(file, "allowDownload") != "1" && !strings.EqualFold(field(file, "allowDownload"), "true") {
		if quota(field(file, "disallowDownloadMessage")) {
			return "", errQuota
		}
		return "", errors.New("该图书不可下载")
	}
	for _, k := range []string{"downloadLink", "downloadUrl", "download", "url", "link", "href", "path", "file"} {
		if link, ok := file[k].(string); ok && strings.TrimSpace(link) != "" {
			return strings.TrimSpace(link), nil
		}
	}
	if file == nil {
		for _, k := range []string{"file", "url", "link", "download"} {
			if link, ok := root[k].(string); ok && strings.TrimSpace(link) != "" {
				return strings.TrimSpace(link), nil
			}
		}
	}
	return "", errLink
}
